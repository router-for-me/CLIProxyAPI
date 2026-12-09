package auth

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
)

func TestRoutingQuotaPartialStatusUsesNewestFlag(t *testing.T) {
	for _, tc := range []struct{ prefix, probePrefix string }{{"X-Codex-", "X-Codex-"}, {"X-Codex-Bengalfox-", "X-Codex-Bengalfox-"}, {"X-Codex-Additional-Gpt-5.3-Codex-Spark-", "X-Codex-Bengalfox-"}} {
		prefix, probePrefix := tc.prefix, tc.probePrefix
		for _, status := range []struct{ name, value string }{{"Allowed", "true"}, {"Limit-Reached", "false"}} {
			t.Run(prefix+status.name, func(t *testing.T) {
				m := NewManager(nil, &EarliestResetSelector{}, nil)
				a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
				if err != nil {
					t.Fatal(err)
				}
				now := time.Now()
				model := "gpt-5.3-codex"
				if prefix != "X-Codex-" {
					model += "-spark"
				}
				denied := poolTestHeaders(probePrefix, 100, now.Add(-time.Minute))
				denied.Set(probePrefix+"Allowed", "false")
				denied.Set(probePrefix+"Limit-Reached", "true")
				m.applyRoutingQuota(a, denied, now.Add(-2*time.Minute))
				turn := internallogging.WithResponseHeadersHolder(context.Background())
				turnHeaders := make(http.Header)
				for key, vals := range denied {
					turnHeaders[prefix+strings.TrimPrefix(key, probePrefix)] = vals
				}
				if strings.Contains(prefix, "Additional-") {
					turnHeaders.Set(prefix+"Limit-Name", model)
				}
				internallogging.SetResponseHeadersAt(turn, turnHeaders, now.Add(-2*time.Minute))
				internallogging.MergeResponseHeaders(turn, poolTestHeaders(prefix, 20, now.Add(5*time.Hour)))
				recovered := make(http.Header)
				recovered.Set(prefix+status.name, status.value)
				internallogging.MergeResponseHeaders(turn, recovered)
				result := Result{AuthID: a.ID, Provider: "codex", Model: model, Success: true}
				m.MarkResult(turn, result)
				current, _ := m.GetByID(a.ID)
				if routingQuotaExhausted(current, time.Now(), model) {
					t.Fatal("older sibling status flag overrode fresh recovery flag")
				}
				freshDenial := make(http.Header)
				freshDenial.Set(prefix+"Limit-Reached", "true")
				internallogging.MergeResponseHeaders(turn, freshDenial)
				m.MarkResult(turn, result)
				current, _ = m.GetByID(a.ID)
				if !routingQuotaExhausted(current, time.Now(), model) {
					t.Fatal("newer explicit denial was ignored")
				}
			})
		}
	}
}
