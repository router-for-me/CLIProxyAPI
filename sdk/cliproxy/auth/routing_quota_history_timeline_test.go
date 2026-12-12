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

func TestRoutingQuotaHistoryMatchesResetTimeline(t *testing.T) {
	for _, initialReset := range []int{30, 60, 120} {
		for timeline := 0; timeline < 81; timeline++ {
			for _, relative := range []bool{false, true} {
				t.Run(fmt.Sprintf("initial=%v/%d/relative=%v", initialReset, timeline, relative), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						base := time.Now().Truncate(time.Second)
						m := NewManager(nil, &EarliestResetSelector{}, nil)
						register := func(id string) *Auth {
							a, err := m.Register(context.Background(), &Auth{ID: id, Provider: "codex", Status: StatusActive})
							if err != nil {
								t.Fatal(err)
							}
							return a
						}
						full, compacted := register("full"), register("compacted")
						ctx := internallogging.WithResponseHeadersHolder(context.Background())
						original := poolTestHeaders("X-Codex-", 100, base.Add(time.Duration(initialReset)*time.Second))
						internallogging.SetResponseHeadersAt(ctx, original, base)
						m.applyRoutingQuota(full, original, base)
						code := timeline
						for _, receipt := range []time.Duration{20, 25, 40, 70} {
							time.Sleep(base.Add(receipt * time.Second).Sub(time.Now()))
							deadline := base.Add([]time.Duration{30, 60, 120}[code%3] * time.Second)
							code /= 3
							h := http.Header{"X-Codex-Primary-Reset-At": {fmt.Sprint(deadline.Unix())}}
							if relative && !deadline.Before(time.Now()) {
								h = http.Header{"X-Codex-Primary-Reset-After-Seconds": {fmt.Sprint(int64(deadline.Sub(time.Now()).Seconds()))}}
							}
							internallogging.MergeResponseHeaders(ctx, h)
							m.applyRoutingQuota(full, h, time.Now())
						}
						m.MarkResult(ctx, Result{AuthID: compacted.ID, Provider: "codex", Model: "model", Success: true})
						a, _ := m.GetByID(full.ID)
						b, _ := m.GetByID(compacted.ID)
						if routingQuotaExhausted(a, time.Now(), "model") != routingQuotaExhausted(b, time.Now(), "model") {
							t.Fatal("compaction changed exhaustion")
						}
						left, right := routingQuotaRetryAt(context.Background(), a, time.Now(), "model"), routingQuotaRetryAt(context.Background(), b, time.Now(), "model")
						if !left.Equal(right) {
							t.Fatalf("retry full=%v compacted=%v", left, right)
						}
						if !routingResetForAuth(a, time.Now(), "model").equal(routingResetForAuth(b, time.Now(), "model")) {
							t.Fatal("compaction changed reset ranking")
						}
					})
				})
			}
		}
	}
}
