package auth

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
)

func TestRoutingQuotaAlreadyResetEvidenceDoesNotDisplacePartial(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		for _, reverse := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/reverse=%v", provider, reverse), func(t *testing.T) {
				now := time.Now().Truncate(time.Second)
				reset := now.Add(30 * time.Second)
				oldHeaders := poolTestHeaders("X-Codex-", 100, now.Add(-time.Minute))
				partial := poolTestHeaders("X-Codex-", 0, reset)
				partial.Del("X-Codex-Primary-Used-Percent")
				partial.Set("X-Codex-Allowed", "false")
				merge := func(a, b QuotaState) (QuotaState, bool) {
					return mergeCodexPoolObservation(a, b, "X-Codex-", time.Time{})
				}
				if provider == "claude" {
					oldHeaders = http.Header{"Anthropic-Ratelimit-Unified-5h-Utilization": {"1"}, "Anthropic-Ratelimit-Unified-5h-Reset": {fmt.Sprint(now.Add(-time.Minute).Unix())}}
					partial = http.Header{"Anthropic-Ratelimit-Unified-5h-Reset": {fmt.Sprint(reset.Unix())}}
					merge = func(a, b QuotaState) (QuotaState, bool) { return mergeClaudeRoutingObservation(a, b, time.Time{}) }
				}
				old, latest := QuotaState{}, QuotaState{}
				old.ObserveResponseHeadersForProvider(provider, oldHeaders, now.Add(-5*time.Minute))
				latest.ObserveResponseHeadersForProvider(provider, partial, now)
				old, _ = merge(QuotaState{}, old)
				latest, _ = merge(QuotaState{}, latest)
				if reverse {
					old, latest = latest, old
				}
				combined, _ := merge(old, latest)
				a := &Auth{Provider: provider, Status: StatusActive, Quota: combined}
				if got := routingResetForAuth(a, now, "model").at; !got.Equal(reset) {
					t.Fatalf("reset=%v want current partial reset", got)
				}
				if provider == "codex" {
					if got := routingQuotaRetryAt(context.Background(), a, now, "model"); !got.Equal(reset) {
						t.Fatalf("retry=%v want %v", got, reset)
					}
					if routingQuotaExhausted(a, reset, "model") {
						t.Fatal("new refusal outlived its reset")
					}
				}
			})
		}
	}
}

func TestVerifyInferenceMasksFirstLateNativeObservation(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		t.Run(provider, func(t *testing.T) {
			m, a, _, model, sibling, record := nativeVerifyFixture(t, provider, true)
			old := time.Now().Add(-time.Minute)
			zero := 0.0
			m.applyRoutingQuotaSnapshot(a, &RoutingQuotaSnapshot{Windows: []RoutingQuotaWindow{{PeriodSeconds: 18000, ResetAt: time.Now().Add(time.Hour), RemainingFraction: &zero, Models: []string{model}}}}, old)
			updated, err := m.VerifyInference(context.Background(), a.ID, model)
			if err != nil || !updated.InferenceVerified {
				t.Fatalf("verify failed: %v", err)
			}
			record(model, old)
			record(sibling, old)
			current, _ := m.GetByID(a.ID)
			if !m.IsAuthAvailableForModel(current, model, time.Now()) {
				t.Fatal("first late native window resurrected pre-verify exhaustion")
			}
			if m.IsAuthAvailableForModel(current, sibling, time.Now()) {
				t.Fatal("verify released independent native sibling")
			}
			record(model, time.Now())
			current, _ = m.GetByID(a.ID)
			if m.IsAuthAvailableForModel(current, model, time.Now()) {
				t.Fatal("fresh native window ignored")
			}
		})
	}
}

func TestRoutingQuotaCodexExhaustionWithoutDuration(t *testing.T) {
	for _, prefix := range []string{"X-Codex-", "X-Codex-Bengalfox-", "X-Codex-Additional-Gpt-5.3-Codex-Spark-"} {
		for _, hasReset := range []bool{false, true} {
			for _, partial := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/reset=%v/partial=%v", prefix, hasReset, partial), func(t *testing.T) {
					m := NewManager(nil, &EarliestResetSelector{}, nil)
					a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
					if err != nil {
						t.Fatal(err)
					}
					now := time.Now().Truncate(time.Second)
					old := now.Add(-time.Minute)
					reset := now.Add(30 * time.Second)
					model := "gpt-5.3-codex"
					if prefix != "X-Codex-" {
						model += "-spark"
					}
					h := poolTestHeaders(prefix, 100, reset)
					h.Del(prefix + "Primary-Window-Minutes")
					if !hasReset {
						h.Del(prefix + "Primary-Reset-At")
					}
					h.Set(prefix+"Limit-Name", model)
					for key, vals := range secondaryTestHeaders(prefix, 20, now.Add(24*time.Hour)) {
						h[key] = vals
					}
					ctx := internallogging.WithResponseHeadersHolder(context.Background())
					internallogging.SetResponseHeadersAt(ctx, h, old)
					if partial {
						later := http.Header{}
						later.Set(prefix+"Primary-Reset-At", fmt.Sprint(now.Add(2*time.Hour).Unix()))
						internallogging.MergeResponseHeaders(ctx, later)
					}
					retry := time.Second
					m.MarkResult(ctx, Result{AuthID: a.ID, Provider: "codex", Model: model, Error: &Error{HTTPStatus: 429, Message: "raw quota error"}, RetryAfter: &retry})
					current, _ := m.GetByID(a.ID)
					if !routingQuotaExhausted(current, now, model) {
						t.Fatal("missing duration discarded explicit exhaustion")
					}
					// A later reset-only frame replaces the earlier deadline, but
					// cannot extend exhaustion beyond the original usage lifetime.
					want := old.Add(routingQuotaMaxAge)
					if hasReset && !partial {
						want = reset
					}
					if got := routingQuotaRetryAt(context.Background(), current, now, model); !got.Equal(want) {
						t.Fatalf("retry=%v want %v", got, want)
					}
					if routingQuotaExhausted(current, want, model) {
						t.Fatal("unknown-duration window did not recover")
					}
				})
			}
		}
	}
}
