package auth

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestRoutingQuotaHistoryHealthyDurationRetainsReset(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	reset := now.Add(30 * time.Second)
	m := NewManager(nil, &EarliestResetSelector{}, nil)
	a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
	if err != nil {
		t.Fatal(err)
	}
	ctx := internallogging.WithResponseHeadersHolder(context.Background())
	internallogging.SetResponseHeadersAt(ctx, poolTestHeaders("X-Codex-", 80, reset), now.Add(-time.Minute))
	internallogging.MergeResponseHeaders(ctx, http.Header{"X-Codex-Primary-Used-Percent": {"90"}, "X-Codex-Primary-Window-Minutes": {"300"}})
	internallogging.MergeResponseHeaders(ctx, http.Header{"X-Codex-Primary-Used-Percent": {"100"}})
	m.MarkResult(ctx, Result{AuthID: a.ID, Provider: "codex", Model: "model", Success: true})
	current, _ := m.GetByID(a.ID)
	if got := routingQuotaRetryAt(context.Background(), current, time.Now(), "model"); !got.Equal(reset) {
		t.Fatalf("retry=%v want=%v", got, reset)
	}
}

func TestRoutingQuotaVerificationAppliesCurrentRecoveryHeaders(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		for _, independent := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/independent=%v", provider, independent), func(t *testing.T) {
				m := NewManager(nil, &EarliestResetSelector{}, nil)
				a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: provider, Status: StatusActive})
				if err != nil {
					t.Fatal(err)
				}
				registry.GetGlobalRegistry().RegisterClient(a.ID, provider, []*registry.ModelInfo{{ID: "model"}})
				defer registry.GetGlobalRegistry().UnregisterClient(a.ID)
				e := &issue7737VerifyExecutor{id: provider}
				e.onStream = func(ctx context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
					now := time.Now()
					bad := poolTestHeaders("X-Codex-", 100, now.Add(time.Hour))
					healthy := poolTestHeaders("X-Codex-", 20, now.Add(time.Hour))
					if provider == "claude" {
						bad = http.Header{"Anthropic-Ratelimit-Unified-5h-Utilization": {"1"}, "Anthropic-Ratelimit-Unified-5h-Reset": {fmt.Sprint(now.Add(time.Hour).Unix())}}
						healthy = http.Header{"Anthropic-Ratelimit-Unified-5h-Utilization": {"0.2"}, "Anthropic-Ratelimit-Unified-5h-Reset": {fmt.Sprint(now.Add(time.Hour).Unix())}}
					}
					observation := internallogging.WithResponseHeadersHolder(context.Background())
					internallogging.SetResponseHeadersAt(observation, bad, now)
					m.MarkResult(observation, Result{AuthID: a.ID, Provider: provider, Model: "model", Success: true})
					if independent {
						zero := 0.0
						m.applyRoutingQuotaSnapshot(a, &RoutingQuotaSnapshot{Windows: []RoutingQuotaWindow{{PeriodSeconds: 604800, RemainingFraction: &zero, ResetAt: now.Add(24 * time.Hour)}}}, time.Now())
					}
					internallogging.SetResponseHeadersAt(ctx, healthy, time.Now())
					return &cliproxyexecutor.StreamResult{Chunks: issue7737CompletedStream()}, nil
				}
				m.RegisterExecutor(e)
				got, err := m.VerifyInference(context.Background(), a.ID, "model")
				if independent {
					if err == nil || got == nil || !routingQuotaExhausted(got, time.Now(), "model") {
						t.Fatal("independent exhaustion failed to veto verification")
					}
				} else if err != nil || got == nil || !got.InferenceVerified || !m.IsAuthAvailableForModel(got, "model", time.Now()) {
					t.Fatalf("current healthy response not verified: %v", err)
				}
			})
		}
	}
}

func TestRoutingQuotaDispatchedOldOwnerCannotPublishSameToken(t *testing.T) {
	for _, fromContext := range []bool{false, true} {
		for _, replaceOwner := range []bool{false, true} {
			t.Run(fmt.Sprintf("context=%v/replace=%v", fromContext, replaceOwner), func(t *testing.T) {
				m := NewManager(nil, &EarliestResetSelector{}, nil)
				a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive, Metadata: map[string]any{"access_token": "shared", "account_id": "old-account"}})
				if err != nil {
					t.Fatal(err)
				}
				ctx := withDispatchedRoutingQuotaModel(internallogging.WithResponseHeadersHolder(context.Background()), a, "model")
				replacement := a.Clone()
				if replaceOwner {
					replacement.Metadata["account_id"] = "new-account"
				} else {
					replacement.Metadata["refresh_token"] = "renewed-grant"
				}
				replacement.Quota = QuotaState{}
				if _, err := m.Update(context.Background(), replacement); err != nil {
					t.Fatal(err)
				}
				internallogging.SetResponseHeaders(ctx, poolTestHeaders("X-Codex-", 100, time.Now().Add(time.Hour)))
				version := a.CredentialVersion
				if fromContext {
					version = 0
				} else {
					ctx = internallogging.WithResponseHeadersHolder(context.Background())
					internallogging.SetResponseHeaders(ctx, poolTestHeaders("X-Codex-", 100, time.Now().Add(time.Hour)))
				}
				m.MarkResult(ctx, Result{AuthID: a.ID, Provider: "codex", Model: "model", Success: true, AccessToken: "shared", CredentialVersion: version, RegistrationEpoch: a.RegistrationEpoch})
				current, _ := m.GetByID(a.ID)
				if blocked := routingQuotaExhausted(current, time.Now(), "model"); blocked == replaceOwner {
					t.Fatalf("old response exhaustion=%v replace-owner=%v", blocked, replaceOwner)
				}
			})
		}
	}
}
