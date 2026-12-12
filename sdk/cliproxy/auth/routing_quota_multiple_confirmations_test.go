package auth

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
)

func TestRoutingQuotaMultipleIntermediateConfirmations(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		base := time.Now().Truncate(time.Second).Add(-2 * time.Minute)
		for _, provider := range []string{"codex", "claude"} {
			for _, intermediateDeadline := range []bool{false, true} {
				usedKey, resetKey := "X-Codex-Primary-Used-Percent", "X-Codex-Primary-Reset-At"
				healthy, exhausted := "20", "100"
				if provider == "claude" {
					usedKey, resetKey = "Anthropic-Ratelimit-Unified-5h-Utilization", "Anthropic-Ratelimit-Unified-5h-Reset"
					healthy, exhausted = "0.2", "1"
				}
				reset := func(n int) string { return fmt.Sprint(base.Add(time.Duration(n) * time.Second).Unix()) }
				frames := []http.Header{{usedKey: {healthy}, resetKey: {reset(120)}}, {resetKey: {reset(120)}}, {usedKey: {exhausted}, resetKey: {reset(30)}}, {resetKey: {reset(120)}}, {resetKey: {reset(120)}}}
				receipts, checkAt := []int{0, 20, 22, 25, 40}, 45
				if intermediateDeadline {
					frames[0][resetKey] = []string{reset(30)}
					frames[1][resetKey] = []string{reset(60)}
					receipts, checkAt = []int{0, 25, 20, 40, 70}, 75
				}

				for i := range 5 {
					for j := range 5 {
						for k := range 5 {
							for l := range 5 {
								if i == j || i == k || i == l || j == k || j == l || k == l {
									continue
								}
								order := []int{i, j, k, l, 10 - i - j - k - l}
								m := NewManager(nil, &EarliestResetSelector{}, nil)
								a, err := m.Register(context.Background(), &Auth{ID: "account", Provider: provider, Status: StatusActive})
								if err != nil {
									t.Fatal(err)
								}
								for _, idx := range order {
									ctx := internallogging.WithResponseHeadersHolder(context.Background())
									internallogging.SetResponseHeadersAt(ctx, frames[idx], base.Add(time.Duration(receipts[idx])*time.Second))
									m.MarkResult(ctx, Result{AuthID: a.ID, Provider: provider, Model: "model", Success: true})
								}
								current, _ := m.GetByID(a.ID)
								if !routingQuotaExhausted(current, base.Add(time.Duration(checkAt)*time.Second), "model") {
									t.Fatalf("provider=%s order=%v lost intermediate confirmation", provider, order)
								}
							}
						}
					}
				}
			}
		}
	})
}
