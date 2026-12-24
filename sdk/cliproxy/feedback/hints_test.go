package feedback

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

func TestFailureRetryHintsCapsCodexUsageLimit(t *testing.T) {
	delay, absolute := FailureRetryHints("codex", usage.Failure{
		StatusCode: 429,
		Body:       `{"error":{"type":"usage_limit_reached","resets_at":4102444800,"resets_in_seconds":244741}}`,
	})
	if delay == nil || *delay > CodexUsageLimitMaxCooldown {
		t.Fatalf("delay = %v, want capped at %v", delay, CodexUsageLimitMaxCooldown)
	}
	if absolute != nil {
		t.Fatalf("absolute reset = %v, want nil when capped", absolute)
	}
}

func TestFailureRetryHintsAcceptsCodeOnlyCodexUsageLimit(t *testing.T) {
	delay, _ := FailureRetryHints("codex", usage.Failure{
		StatusCode: 429,
		Body:       `{"error":{"code":"usage_limit_reached","resets_in_seconds":244741}}`,
	})
	if delay == nil || *delay != CodexUsageLimitMaxCooldown {
		t.Fatalf("delay = %v, want %v", delay, CodexUsageLimitMaxCooldown)
	}
}
