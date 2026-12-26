package auth

import (
	"context"
	"net/http"
	"testing"
	"time"

	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

func TestSubscriptionRecoveryKeepsIndependentCooldowns(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		t.Run(provider, func(t *testing.T) {
			ctx := WithSkipPersist(internallogging.WithResponseHeadersHolder(context.Background()))
			manager := NewManager(nil, &RoundRobinSelector{}, nil)
			store := &recordingCooldownStateStore{}
			manager.SetCooldownStateStore(store)
			authID := "subscription-recovery-" + provider
			reg := registry.GetGlobalRegistry()
			reg.RegisterClient(authID, provider, []*registry.ModelInfo{{ID: "main", Type: provider}, {ID: "other", Type: provider}})
			t.Cleanup(func() { reg.UnregisterClient(authID) })
			if _, errRegister := manager.Register(ctx, &Auth{ID: authID, Provider: provider}); errRegister != nil {
				t.Fatal(errRegister)
			}

			retry := 2 * time.Hour
			manager.MarkResult(ctx, Result{AuthID: authID, Provider: provider, Model: "other",
				Error: &Error{HTTPStatus: http.StatusTooManyRequests, Message: "unrelated request rate limit"}, RetryAfter: &retry})
			out := Result{AuthID: authID, Provider: provider, Model: "main", CredentialScope: true, RetryAfter: &retry}
			recovered := map[string]bool{"plan": true}
			if provider == "codex" {
				out.Error = &Error{HTTPStatus: http.StatusTooManyRequests, Message: `{"error":{"type":"usage_limit_reached"}}`}
			} else {
				out.Error = &Error{HTTPStatus: http.StatusTooManyRequests, Code: "rate_limit_error"}
				internallogging.SetResponseHeaders(ctx, http.Header{"Anthropic-Ratelimit-Unified-5h-Status": {"rejected"}, "Anthropic-Ratelimit-Unified-7d-Status": {"rejected"}})
				recovered = map[string]bool{"5h": true, "7d": true}
			}
			manager.MarkResult(ctx, out)
			stale, _ := manager.GetByID(authID)
			manager.MarkResult(ctx, out)
			blocked, _ := manager.GetByID(authID)
			deadline := blocked.Quota.NextRecoverAt
			if blocked.Quota.Reason != "credential_quota" || deadline.IsZero() {
				t.Fatalf("429 did not establish credential quota cooldown: %+v", blocked.Quota)
			}
			if out, _, _ := isAuthBlockedForModel(blocked, "main", deadline.Add(-time.Second)); !out {
				t.Fatal("credential was selectable before reset")
			}
			if out, _, _ := isAuthBlockedForModel(blocked, "main", deadline); out {
				t.Fatal("credential kept cooling after reported reset")
			}
			if errRecover := manager.RecoverSubscriptionQuota(ctx, stale, recovered); errRecover != nil {
				t.Fatal(errRecover)
			}
			stillBlocked, _ := manager.GetByID(authID)
			if !stillBlocked.Quota.Exceeded {
				t.Fatal("stale probe removed a newer cooldown")
			}
			if errRecover := manager.RecoverSubscriptionQuota(ctx, stillBlocked, map[string]bool{"5h": true}); errRecover != nil {
				t.Fatal(errRecover)
			}
			stillBlocked, _ = manager.GetByID(authID)
			if !stillBlocked.Quota.Exceeded {
				t.Fatal("incomplete probe removed an active cooldown")
			}
			if errRecover := manager.RecoverSubscriptionQuota(ctx, stillBlocked, recovered); errRecover != nil {
				t.Fatal(errRecover)
			}
			after, _ := manager.GetByID(authID)
			if out, _, _ := isAuthBlockedForModel(after, "main", time.Now()); out {
				t.Fatal("fresh quota reading did not release the blocked model")
			}
			if out, _, _ := isAuthBlockedForModel(after, "other", time.Now()); !out {
				t.Fatal("credential recovery cleared the independent model cooldown")
			}
			for _, record := range store.savedRecords() {
				if record.Quota.Reason == "credential_quota" {
					t.Fatal("recovered quota cooldown was left in the store")
				}
			}
		})
	}
}
