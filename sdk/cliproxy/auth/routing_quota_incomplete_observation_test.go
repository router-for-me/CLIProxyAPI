package auth

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
)

func TestRoutingQuotaClaudeRetryOnlyPreservesLastWindow(t *testing.T) {
	for _, scoped := range []bool{false, true} {
		t.Run(fmt.Sprint(scoped), func(t *testing.T) {
			m := NewManager(nil, &EarliestResetSelector{}, nil)
			cfg := &internalconfig.Config{}
			cfg.Claude.ModelLevelCooling = scoped
			m.SetConfig(cfg)
			a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "claude", Status: StatusActive})
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			observed := now.Add(-2 * time.Minute)
			model := "claude-sonnet-4-6"
			record := func(headers http.Header, at time.Time, success bool) {
				ctx := internallogging.WithResponseHeadersHolder(context.Background())
				internallogging.SetResponseHeadersAt(ctx, headers, at)
				result := Result{AuthID: a.ID, Provider: "claude", Model: model, Success: success}
				if !success {
					retry := 30 * time.Second
					result.Error = &Error{HTTPStatus: 429, Message: "per-minute limit"}
					result.RetryAfter = &retry
				}
				m.MarkResult(ctx, result)
			}
			headers := http.Header{"Anthropic-Ratelimit-Unified-5h-Utilization": {"1"}, "Anthropic-Ratelimit-Unified-5h-Reset": {fmt.Sprint(now.Add(time.Hour).Unix())}}
			record(headers, observed, true)
			record(http.Header{"Retry-After": {"30"}}, now, false)
			current, _ := m.GetByID(a.ID)
			if !routingQuotaExhausted(current, now.Add(time.Minute), model) {
				t.Fatal("retry-only response erased exhausted Claude window")
			}
			if current.Quota.Signals["Retry-After"] != "30" {
				t.Fatal("raw response observation no longer represents retry-only response")
			}
			if got := routingQuotaExhausted(current, now.Add(time.Minute), "claude-opus-4-6"); got == scoped {
				t.Fatal("independent model scope changed")
			}
			if routingQuotaExhausted(current, observed.Add(routingQuotaMaxAge), model) {
				t.Fatal("retry-only response extended old window freshness")
			}
			headers.Set("Anthropic-Ratelimit-Unified-5h-Utilization", "0.2")
			record(headers, time.Now(), true)
			current, _ = m.GetByID(a.ID)
			if routingQuotaExhausted(current, time.Now(), model) {
				t.Fatal("complete Claude recovery was ignored")
			}
		})
	}
}

func TestRoutingQuotaCodexIncompleteUsageCannotReplaceKnownWindow(t *testing.T) {
	for _, prefix := range []string{"X-Codex-", "X-Codex-Bengalfox-", "X-Codex-Additional-Gpt-5.3-Codex-Spark-"} {
		for _, window := range []string{"Primary", "Secondary"} {
			for _, scoped := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s%s/scoped=%v", prefix, window, scoped), func(t *testing.T) {
					m := NewManager(nil, &EarliestResetSelector{}, nil)
					cfg := &internalconfig.Config{}
					cfg.Codex.ModelLevelCooling = scoped
					m.SetConfig(cfg)
					a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
					if err != nil {
						t.Fatal(err)
					}
					model := "gpt-5.3-codex"
					if prefix != "X-Codex-" {
						model += "-spark"
					}
					now := time.Now()
					observed := now.Add(-2 * time.Minute)
					headers := poolTestHeaders(prefix, 100, now.Add(time.Hour))
					if window == "Secondary" {
						headers = secondaryTestHeaders(prefix, 100, now.Add(time.Hour))
					}
					headers.Set(prefix+"Limit-Name", model)
					record := func(h http.Header, at time.Time, success bool) {
						ctx := internallogging.WithResponseHeadersHolder(context.Background())
						internallogging.SetResponseHeadersAt(ctx, h, at)
						result := Result{AuthID: a.ID, Provider: "codex", Model: model, Success: success}
						if !success {
							result.Error = &Error{HTTPStatus: 500, Message: "incomplete quota headers"}
						}
						m.MarkResult(ctx, result)
					}
					record(headers, observed, true)
					headers.Del(prefix + window + "-Used-Percent")
					record(headers, now, false)
					current, _ := m.GetByID(a.ID)
					if !routingQuotaExhausted(current, now.Add(time.Minute), model) {
						t.Fatal("missing usage erased known exhaustion")
					}
					if routingQuotaExhausted(current, observed.Add(routingQuotaMaxAge), model) {
						t.Fatal("incomplete frame refreshed old window")
					}
					headers.Set(prefix+window+"-Used-Percent", "20")
					record(headers, time.Now(), true)
					current, _ = m.GetByID(a.ID)
					if routingQuotaExhausted(current, time.Now(), model) {
						t.Fatal("complete Codex recovery was ignored")
					}
				})
			}
		}
	}
}
