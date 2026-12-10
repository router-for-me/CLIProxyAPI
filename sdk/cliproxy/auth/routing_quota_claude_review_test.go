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

func TestRoutingQuotaClaudeRetainsUsageAcrossResetOnlyResponses(t *testing.T) {
	for _, scoped := range []bool{false, true} {
		for _, partial := range []string{"reset only", "healthy sibling"} {
			t.Run(fmt.Sprintf("scoped=%v/%s", scoped, partial), func(t *testing.T) {
				m := NewManager(nil, &EarliestResetSelector{}, nil)
				cfg := &internalconfig.Config{}
				cfg.Claude.ModelLevelCooling = scoped
				m.SetConfig(cfg)
				a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "claude", Status: StatusActive})
				if err != nil {
					t.Fatal(err)
				}
				now := time.Now()
				old := now.Add(-2 * time.Minute)
				model := "claude-sonnet-4-6"
				record := func(h http.Header, at time.Time, success bool) {
					ctx := internallogging.WithResponseHeadersHolder(context.Background())
					internallogging.SetResponseHeadersAt(ctx, h, at)
					r := Result{AuthID: a.ID, Provider: "claude", Model: model, Success: success}
					if !success {
						retry := 30 * time.Second
						r.Error = &Error{HTTPStatus: 429, Message: "minute limit"}
						r.RetryAfter = &retry
					}
					m.MarkResult(ctx, r)
				}
				initial := http.Header{"Anthropic-Ratelimit-Unified-5h-Utilization": {"1"}, "Anthropic-Ratelimit-Unified-5h-Reset": {fmt.Sprint(now.Add(time.Hour).Unix())}}
				record(initial, old, true)
				partialHeaders := http.Header{"Retry-After": {"30"}, "Anthropic-Ratelimit-Unified-5h-Reset": {fmt.Sprint(now.Add(time.Hour).Unix())}}
				if partial == "healthy sibling" {
					partialHeaders = http.Header{"Anthropic-Ratelimit-Unified-7d-Utilization": {"0.2"}, "Anthropic-Ratelimit-Unified-7d-Reset": {fmt.Sprint(now.Add(24 * time.Hour).Unix())}}
				}
				record(partialHeaders, now, false)
				current, _ := m.GetByID(a.ID)
				if !routingQuotaExhausted(current, now.Add(time.Minute), model) {
					t.Fatal("partial response erased exhausted window")
				}
				if routingQuotaExhausted(current, old.Add(routingQuotaMaxAge), model) {
					t.Fatal("partial response refreshed old exhaustion")
				}
				initial.Set("Anthropic-Ratelimit-Unified-5h-Utilization", "0.2")
				record(initial, time.Now(), true)
				current, _ = m.GetByID(a.ID)
				if routingQuotaExhausted(current, time.Now(), model) {
					t.Fatal("fresh usage did not establish recovery")
				}
			})
		}
	}
}

func TestRoutingQuotaClaudeExhaustionWithoutReset(t *testing.T) {
	for _, window := range []string{"5h", "7d"} {
		for _, evidence := range []string{"Utilization", "Status"} {
			t.Run(window+"/"+evidence, func(t *testing.T) {
				now := time.Now()
				value := "1.05"
				if evidence == "Status" {
					value = "rejected"
				}
				q := QuotaState{}
				q.ObserveResponseHeadersForProvider("claude", http.Header{"Anthropic-Ratelimit-Unified-" + window + "-" + evidence: {value}}, now)
				a := &Auth{Provider: "claude", Status: StatusActive, Quota: q}
				if !routingQuotaExhausted(a, now, "claude-sonnet-4-6") {
					t.Fatal("missing reset discarded exhaustion")
				}
				if got := routingQuotaRetryAt(context.Background(), a, now, "claude-sonnet-4-6"); !got.Equal(now.Add(routingQuotaMaxAge)) {
					t.Fatalf("retry=%v want observation expiry", got)
				}
				if routingQuotaExhausted(a, now.Add(routingQuotaMaxAge), "claude-sonnet-4-6") {
					t.Fatal("missing-reset exhaustion never expired")
				}
				m := NewManager(nil, &EarliestResetSelector{}, nil)
				a.ID = t.Name()
				registered, err := m.Register(context.Background(), a)
				if err != nil {
					t.Fatal(err)
				}
				ctx := internallogging.WithResponseHeadersHolder(context.Background())
				internallogging.SetResponseHeadersAt(ctx, http.Header{"Anthropic-Ratelimit-Unified-" + window + "-" + evidence: {value}}, now)
				retry := 30 * time.Second
				m.MarkResult(ctx, Result{AuthID: registered.ID, Provider: "claude", Model: "claude-sonnet-4-6", Error: &Error{HTTPStatus: 429, Message: "quota"}, RetryAfter: &retry})
				current, _ := m.GetByID(a.ID)
				if m.IsAuthAvailableForModel(current, "claude-sonnet-4-6", now.Add(time.Minute)) {
					t.Fatal("short actual cooldown bypassed unknown-reset routing exhaustion")
				}
			})
		}
	}
}
