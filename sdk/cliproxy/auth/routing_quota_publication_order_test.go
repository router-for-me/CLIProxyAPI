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

func TestRoutingQuotaPublicationOrderMatchesReceiptOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		base := time.Now().Truncate(time.Second).Add(-time.Minute)
		for _, provider := range []string{"codex", "claude"} {
			// Three initial deadlines, three corrections, four full/usage-only
			// updates and three final deadlines, in two receipt orders and all 24
			// publication orders.
			for scenario := range 216 {
				initial := []int{30, 60, 120}[scenario%3]
				correction := []int{30, 60, 120}[scenario/3%3]
				full := []int{0, 30, 60, 120}[scenario/9%4]
				latest := []int{30, 60, 120}[scenario/36%3]
				usedKey, resetKey := "X-Codex-Primary-Used-Percent", "X-Codex-Primary-Reset-At"
				healthy, exhausted := "20", "100"
				if provider == "claude" {
					usedKey, resetKey = "Anthropic-Ratelimit-Unified-5h-Utilization", "Anthropic-Ratelimit-Unified-5h-Reset"
					healthy, exhausted = "0.2", "1"
				}
				reset := func(n int) string { return fmt.Sprint(base.Add(time.Duration(n) * time.Second).Unix()) }
				frames := []http.Header{{usedKey: {healthy}, resetKey: {reset(initial)}}, {resetKey: {reset(correction)}}, {usedKey: {exhausted}}, {resetKey: {reset(latest)}}}
				if full != 0 {
					frames[2][resetKey] = []string{reset(full)}
				}
				receipts := []int{0, 10, 20, 40}
				if scenario >= 108 {
					receipts[1], receipts[2] = receipts[2], receipts[1]
				}
				run := func(order []int) *Auth {
					m := NewManager(nil, &EarliestResetSelector{}, nil)
					a, err := m.Register(context.Background(), &Auth{ID: "account", Provider: provider, Status: StatusActive})
					if err != nil {
						t.Fatal(err)
					}
					for _, i := range order {
						ctx := internallogging.WithResponseHeadersHolder(context.Background())
						internallogging.SetResponseHeadersAt(ctx, frames[i], base.Add(time.Duration(receipts[i])*time.Second))
						m.MarkResult(ctx, Result{AuthID: a.ID, Provider: provider, Model: "model", Success: true})
					}
					a, _ = m.GetByID(a.ID)
					return a
				}
				receiptOrder := []int{0, 1, 2, 3}
				if scenario >= 108 {
					receiptOrder[1], receiptOrder[2] = receiptOrder[2], receiptOrder[1]
				}
				expected := run(receiptOrder)
				for i := range 4 {
					for j := range 4 {
						for k := range 4 {
							if i == j || i == k || j == k {
								continue
							}
							order := []int{i, j, k, 6 - i - j - k}
							got := run(order)
							for _, seconds := range []int{45, 60, 120} {
								at := base.Add(time.Duration(seconds) * time.Second)
								if routingQuotaExhausted(got, at, "model") != routingQuotaExhausted(expected, at, "model") || !routingResetForAuth(got, at, "model").equal(routingResetForAuth(expected, at, "model")) || !routingQuotaRetryAt(context.Background(), got, at, "model").Equal(routingQuotaRetryAt(context.Background(), expected, at, "model")) {
									t.Fatalf("provider=%s receipts=%v initial=%d correction=%d full=%d latest=%d order=%v at=%d got=%v expected=%v", provider, receipts, initial, correction, full, latest, order, seconds, routingQuotaExhausted(got, at, "model"), routingQuotaExhausted(expected, at, "model"))
								}
							}
						}
					}
				}
			}
		}
	})
}
