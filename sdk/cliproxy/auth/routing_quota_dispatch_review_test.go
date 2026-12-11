package auth

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type quotaReloadExecutor struct {
	schedulerTestExecutor
	reload func(context.Context, cliproxyexecutor.Request)
}

func (e quotaReloadExecutor) Execute(ctx context.Context, a *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	e.reload(ctx, req)
	return cliproxyexecutor.Response{Payload: []byte(`{"status":"completed","output":[]}`)}, nil
}
func (e quotaReloadExecutor) ExecuteStream(ctx context.Context, a *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	e.reload(ctx, req)
	ch := make(chan cliproxyexecutor.StreamChunk, 1)
	ch <- cliproxyexecutor.StreamChunk{Payload: []byte("data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[]}}\n\n")}
	close(ch)
	return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
}
func TestRoutingQuotaAliasReloadKeepsDispatchedScope(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprint(stream), func(t *testing.T) {
			m := NewManager(nil, &EarliestResetSelector{}, nil)
			cfg := func(upstream string) *internalconfig.Config {
				c := &internalconfig.Config{}
				c.Claude.ModelLevelCooling = true
				c.ClaudeKey = []internalconfig.ClaudeKey{{APIKey: "synthetic-key", Models: []internalconfig.ClaudeModel{{Name: upstream, Alias: "public"}}}}
				return c
			}
			m.SetConfig(cfg("claude-opus-4-6"))
			a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "claude", Status: StatusActive, Attributes: map[string]string{"api_key": "synthetic-key"}})
			if err != nil {
				t.Fatal(err)
			}
			registry.GetGlobalRegistry().RegisterClient(a.ID, "claude", []*registry.ModelInfo{{ID: "public"}, {ID: "claude-opus-4-6"}, {ID: "claude-sonnet-4-6"}})
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(a.ID) })
			m.RegisterExecutor(quotaReloadExecutor{schedulerTestExecutor: schedulerTestExecutor{provider: "claude"}, reload: func(ctx context.Context, req cliproxyexecutor.Request) {
				if req.Model != "claude-opus-4-6" {
					t.Fatalf("dispatched model %q", req.Model)
				}
				m.SetConfig(cfg("claude-sonnet-4-6"))
				internallogging.SetResponseHeaders(ctx, http.Header{"Anthropic-Ratelimit-Unified-5h-Utilization": {"1"}, "Anthropic-Ratelimit-Unified-5h-Reset": {fmt.Sprint(time.Now().Add(time.Hour).Unix())}})
			}})
			req := cliproxyexecutor.Request{Model: "public", Payload: []byte(`{"model":"public","input":[]}`)}
			if stream {
				r, e := m.ExecuteStream(context.Background(), []string{"claude"}, req, cliproxyexecutor.Options{})
				if e != nil {
					t.Fatal(e)
				}
				for c := range r.Chunks {
					if c.Err != nil {
						t.Fatal(c.Err)
					}
				}
			} else {
				if _, e := m.Execute(context.Background(), []string{"claude"}, req, cliproxyexecutor.Options{}); e != nil {
					t.Fatal(e)
				}
			}
			current, _ := m.GetByID(a.ID)
			if !m.IsAuthAvailableForModel(current, "public", time.Now()) {
				t.Fatal("Opus response blocked new Sonnet alias")
			}
			if _, ok := current.Quota.routingScopes["claude-opus-4-6"]; !ok {
				t.Fatalf("dispatched scope lost: %v", current.Quota.routingScopes)
			}
		})
	}
}
func TestRoutingQuotaPartialDenialKeepsKnownExhaustion(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	zero := 0.0
	reset := now.Add(10 * time.Minute)
	known := &RoutingQuotaSnapshot{ObservedAt: now.Add(-2 * time.Minute), Windows: []RoutingQuotaWindow{{Name: "weekly", PeriodSeconds: 604800, ResetAt: reset, RemainingFraction: &zero}}}
	partial := &RoutingQuotaSnapshot{ObservedAt: now, Windows: []RoutingQuotaWindow{{Name: "secondary", PeriodSeconds: 604800, ResetAt: reset, observedAt: now, deniedAt: now.Add(-routingQuotaMaxAge + time.Minute)}}}
	a := &Auth{Provider: "plugin", Status: StatusActive, Quota: QuotaState{Routing: reconcileRoutingSources(known, partial, "model")}}
	if got := routingQuotaRetryAt(context.Background(), a, now, "model"); !got.Equal(reset) {
		t.Fatalf("retry at %v, want known exhaustion reset %v", got, reset)
	}
	if !routingQuotaExhausted(a, now.Add(2*time.Minute), "model") {
		t.Fatal("known exhaustion lost when denial expires")
	}
}
func TestRoutingQuotaVerifyIgnoresNewerAlreadyResetWindow(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	started := now.Add(-time.Minute)
	zero := 0.0
	a := &Auth{Provider: "codex", Status: StatusActive, Quota: QuotaState{Routing: &RoutingQuotaSnapshot{ObservedAt: now, Windows: []RoutingQuotaWindow{
		{Name: "weekly", PeriodSeconds: 604800, RemainingFraction: &zero, ResetAt: now.Add(time.Hour), observedAt: started.Add(-time.Minute)},
		{Name: "primary", PeriodSeconds: 18000, RemainingFraction: &zero, ResetAt: now.Add(-time.Second), observedAt: started.Add(time.Second)},
	}}}}
	if newerRoutingQuotaBlocksVerify(context.Background(), a, "model", started, now) {
		t.Fatal("already-reset primary vetoed verification of old weekly exhaustion")
	}
	if !supersedeVerifiedRoutingQuota(context.Background(), a, "model", started, now) {
		t.Fatal("verification did not retire old exhaustion")
	}
	if routingQuotaExhausted(a, now, "model") {
		t.Fatal("successful verification left the old exclusion active")
	}
}

func TestRoutingQuotaPartialDenialRecoveryAndSourceOrder(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	for _, reverse := range []bool{false, true} {
		for _, freshDenial := range []bool{false, true} {
			t.Run(fmt.Sprintf("reverse=%v/newDenial=%v", reverse, freshDenial), func(t *testing.T) {
				fraction := 0.5
				known := &RoutingQuotaSnapshot{ObservedAt: now.Add(-2 * time.Minute), Windows: []RoutingQuotaWindow{{PeriodSeconds: 604800, ResetAt: now.Add(10 * time.Minute), RemainingFraction: &fraction}}}
				deniedAt := now.Add(-routingQuotaMaxAge + time.Minute)
				if freshDenial {
					deniedAt = now.Add(-time.Minute)
				}
				partial := &RoutingQuotaSnapshot{ObservedAt: now, Windows: []RoutingQuotaWindow{{PeriodSeconds: 604800, ResetAt: now.Add(time.Hour), observedAt: now, deniedAt: deniedAt}}}
				a, b := known, partial
				if reverse {
					a, b = b, a
				}
				auth := &Auth{Provider: "plugin", Status: StatusActive, Quota: QuotaState{Routing: reconcileRoutingSources(a, b, "model")}}
				if got := routingQuotaExhausted(auth, now, "model"); got != freshDenial {
					t.Fatalf("blocked=%v, want %v", got, freshDenial)
				}
				if routingQuotaExhausted(auth, now.Add(routingQuotaMaxAge-time.Minute), "model") {
					t.Fatal("partial reset refreshed expired denial")
				}
				fraction = 0
				auth.Quota.Routing = reconcileRoutingSources(a, b, "model")
				if got := routingQuotaRetryAt(context.Background(), auth, now, "model"); got.Before(now.Add(10 * time.Minute)) {
					t.Fatal("partial denial hid known exhaustion deadline")
				}
			})
		}
	}
}
