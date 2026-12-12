package auth

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
)

func TestRoutingQuotaPartialMetadataCannotRefreshRetainedWindow(t *testing.T) {
	for _, prefix := range []string{"X-Codex-", "X-Codex-Bengalfox-", "X-Codex-Additional-Gpt-5.3-Codex-Spark-"} {
		for _, window := range []string{"Primary", "Secondary"} {
			for _, field := range []string{"Reset-At", "Used-Percent", "Window-Minutes"} {
				t.Run(prefix+window+field, func(t *testing.T) {
					m := NewManager(nil, &EarliestResetSelector{}, nil)
					a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
					if err != nil {
						t.Fatal(err)
					}
					model := "gpt-5.3-codex"
					if prefix != "X-Codex-" {
						model += "-spark"
					}
					now := time.Now()
					headers := func(used int) http.Header {
						h := poolTestHeaders(prefix, used, now.Add(time.Hour))
						if window == "Secondary" {
							h = secondaryTestHeaders(prefix, used, now.Add(time.Hour))
						}
						if strings.Contains(prefix, "Additional-") {
							h.Set(prefix+"Limit-Name", model)
						}
						return h
					}
					turn := internallogging.WithResponseHeadersHolder(context.Background())
					internallogging.SetResponseHeadersAt(turn, headers(20), now.Add(-3*time.Minute))
					m.MarkResult(turn, Result{AuthID: a.ID, Provider: "codex", Model: model, Success: true})
					latest := internallogging.WithResponseHeadersHolder(context.Background())
					internallogging.SetResponseHeadersAt(latest, headers(100), now.Add(-time.Minute))
					m.MarkResult(latest, Result{AuthID: a.ID, Provider: "codex", Model: model, Success: true})
					partial := http.Header{}
					partial.Set(prefix+window+"-"+field, headers(20).Get(prefix+window+"-"+field))
					internallogging.MergeResponseHeaders(turn, partial)
					m.MarkResult(turn, Result{AuthID: a.ID, Provider: "codex", Model: model, Error: &Error{HTTPStatus: 500, Message: "partial quota error"}})
					current, _ := m.GetByID(a.ID)
					if got := routingQuotaExhausted(current, now.Add(time.Minute), model); got != (field != "Used-Percent") {
						t.Fatal("metadata-only updates must preserve exhaustion; fresh usage may recover")
					}
					// A complete later window still establishes recovery.
					internallogging.MergeResponseHeaders(turn, headers(20))
					m.MarkResult(turn, Result{AuthID: a.ID, Provider: "codex", Model: model, Success: true})
					current, _ = m.GetByID(a.ID)
					if routingQuotaExhausted(current, time.Now(), model) {
						t.Fatal("complete recovery window ignored")
					}
				})
			}
		}
	}
}

func TestRoutingQuotaClaudeOverutilizationIsExhausted(t *testing.T) {
	for _, status := range []string{"", "rejected"} {
		for _, used := range []string{"1", "1.05", "10", "0.9", "-0.1", "NaN", "+Inf", "-Inf"} {
			t.Run(status+"/"+used, func(t *testing.T) {
				now := time.Now()
				q := QuotaState{}
				q.ObserveResponseHeadersForProvider("claude", http.Header{
					"Anthropic-Ratelimit-Unified-Status":         {status},
					"Anthropic-Ratelimit-Unified-5h-Utilization": {used},
					"Anthropic-Ratelimit-Unified-5h-Reset":       {fmt.Sprint(now.Add(time.Hour).Unix())},
				}, now)
				a := &Auth{Provider: "claude", Quota: q}
				want := used == "1" || used == "1.05" || used == "10"
				if got := routingQuotaExhausted(a, now, "claude-sonnet-4-6"); got != want {
					t.Fatalf("exhausted=%v want %v", got, want)
				}
			})
		}
	}
}
