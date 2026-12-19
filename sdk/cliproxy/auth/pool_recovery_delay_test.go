package auth

import (
	"testing"
	"time"
)

func TestPoolRecoveryDelayOnlyForExhaustedPool(t *testing.T) {
	now := time.Now()
	if got, ok := PoolRecoveryDelay(newAuthUnavailableError(now.Add(8*time.Hour), now)); !ok || got != 8*time.Hour {
		t.Fatalf("auth unavailable: got %v, %v", got, ok)
	}
	if got, ok := PoolRecoveryDelay(newModelCooldownError("gpt-6.2-sol", "codex", time.Hour)); !ok || got != time.Hour {
		t.Fatalf("model cooldown: got %v, %v", got, ok)
	}
	if _, ok := PoolRecoveryDelay(NewHomeConcurrencyBusyError("busy", 256*time.Second)); ok {
		t.Fatal("per-attempt retry hint reported as pool exhaustion")
	}
}
