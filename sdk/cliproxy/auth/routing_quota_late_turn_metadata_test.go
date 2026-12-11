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

func TestRoutingQuotaLateTurnReconcilesBeforePublication(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		m := NewManager(nil, &EarliestResetSelector{}, nil)
		a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
		if err != nil {
			t.Fatal(err)
		}
		ctx := internallogging.WithResponseHeadersHolder(context.Background())
		internallogging.SetResponseHeadersAt(ctx, poolTestHeaders("X-Codex-", 20, now.Add(30*time.Second)), now)
		time.Sleep(20 * time.Second)
		internallogging.MergeResponseHeaders(ctx, http.Header{"X-Codex-Primary-Used-Percent": {"100"}, "X-Codex-Primary-Window-Minutes": {"300"}})
		time.Sleep(20 * time.Second)
		m.applyRoutingQuota(a, http.Header{"X-Codex-Primary-Reset-At": {fmt.Sprint(now.Add(time.Hour).Unix())}}, time.Now())
		m.MarkResult(ctx, Result{AuthID: a.ID, Provider: "codex", Model: "model", Success: true})
		current, _ := m.GetByID(a.ID)
		if routingQuotaExhausted(current, time.Now(), "model") {
			t.Fatal("late turn inherited next-period reset")
		}
	})
}

func TestRoutingQuotaDenialBasisAcceptsActiveDeadlineCorrection(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		t.Run(fmt.Sprint(reverse), func(t *testing.T) {
			now := time.Now().Truncate(time.Second)
			reset := now.Add(10 * time.Minute)
			m := NewManager(nil, &EarliestResetSelector{}, nil)
			a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
			if err != nil {
				t.Fatal(err)
			}
			original := poolTestHeaders("X-Codex-", 20, now.Add(30*time.Second))
			original.Set("X-Codex-Allowed", "false")
			metadata := http.Header{"X-Codex-Primary-Reset-At": {fmt.Sprint(reset.Unix())}}
			if reverse {
				m.applyRoutingQuota(a, metadata, now)
				m.applyRoutingQuota(a, original, now.Add(-time.Second))
			} else {
				m.applyRoutingQuota(a, original, now.Add(-time.Second))
				m.applyRoutingQuota(a, metadata, now)
			}
			current, _ := m.GetByID(a.ID)
			if got := routingQuotaRetryAt(context.Background(), current, now, "model"); !got.Equal(reset) {
				t.Fatalf("retry=%v want=%v", got, reset)
			}
			if !routingQuotaExhausted(current, now.Add(time.Minute), "model") {
				t.Fatal("stale denial deadline released active refusal")
			}
		})
	}
}
