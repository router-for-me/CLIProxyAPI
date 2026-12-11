package auth

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
)

func TestRoutingQuotaKnownUsageRetainsNewerResetCorrection(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		for _, ordered := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/ordered=%v", provider, ordered), func(t *testing.T) {
				base := time.Now().Truncate(time.Second).Add(-time.Minute)
				old := poolTestHeaders("X-Codex-", 20, base.Add(30*time.Second))
				usage := poolTestHeaders("X-Codex-", 100, base.Add(30*time.Second))
				metadata := http.Header{"X-Codex-Primary-Reset-At": {fmt.Sprint(base.Add(time.Hour).Unix())}}
				sibling := secondaryTestHeaders("X-Codex-", 20, base.Add(time.Hour))
				if provider == "claude" {
					old = http.Header{"Anthropic-Ratelimit-Unified-5h-Utilization": {"0.2"}, "Anthropic-Ratelimit-Unified-5h-Reset": {fmt.Sprint(base.Add(30 * time.Second).Unix())}}
					usage = http.Header{"Anthropic-Ratelimit-Unified-5h-Status": {"rejected"}, "Anthropic-Ratelimit-Unified-5h-Reset": {fmt.Sprint(base.Add(30 * time.Second).Unix())}}
					metadata = http.Header{"Anthropic-Ratelimit-Unified-5h-Reset": {fmt.Sprint(base.Add(time.Hour).Unix())}}
					sibling = http.Header{"Anthropic-Ratelimit-Unified-7d-Utilization": {"0.2"}, "Anthropic-Ratelimit-Unified-7d-Reset": {fmt.Sprint(base.Add(24 * time.Hour).Unix())}}
				}
				m := NewManager(nil, &EarliestResetSelector{}, nil)
				a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: provider, Status: StatusActive})
				if err != nil {
					t.Fatal(err)
				}
				record := func(h http.Header, at time.Time) {
					ctx := internallogging.WithResponseHeadersHolder(context.Background())
					internallogging.SetResponseHeadersAt(ctx, h, at)
					m.MarkResult(ctx, Result{AuthID: a.ID, Provider: provider, Model: "model", Success: true})
				}
				record(old, base)
				if ordered {
					record(usage, base.Add(10*time.Second))
				}
				record(metadata, base.Add(20*time.Second))
				record(sibling, base.Add(25*time.Second))
				if !ordered {
					record(usage, base.Add(10*time.Second))
				}
				current, _ := m.GetByID(a.ID)
				if !routingQuotaExhausted(current, base.Add(40*time.Second), "model") {
					t.Fatal("newer reset correction lost to known usage")
				}
			})
		}
	}
}

func TestRoutingQuotaMetadataCombinesBeforeUsage(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		t.Run(fmt.Sprint(reverse), func(t *testing.T) {
			base := time.Now().Truncate(time.Second).Add(-time.Minute)
			reset := base.Add(120 * time.Second)
			m := NewManager(nil, &EarliestResetSelector{}, nil)
			a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
			if err != nil {
				t.Fatal(err)
			}
			frames := []struct {
				h  http.Header
				at time.Time
			}{{http.Header{"X-Codex-Primary-Reset-At": {fmt.Sprint(reset.Unix())}}, base}, {http.Header{"X-Codex-Primary-Window-Minutes": {"300"}}, base.Add(20 * time.Second)}}
			if reverse {
				frames[0], frames[1] = frames[1], frames[0]
			}
			frames = append(frames, struct {
				h  http.Header
				at time.Time
			}{http.Header{"X-Codex-Primary-Used-Percent": {"100"}}, base.Add(40 * time.Second)})
			for _, frame := range frames {
				ctx := internallogging.WithResponseHeadersHolder(context.Background())
				internallogging.SetResponseHeadersAt(ctx, frame.h, frame.at)
				m.MarkResult(ctx, Result{AuthID: a.ID, Provider: "codex", Model: "model", Success: true})
			}
			current, _ := m.GetByID(a.ID)
			if got := routingQuotaRetryAt(context.Background(), current, base.Add(40*time.Second), "model"); !got.Equal(reset) {
				t.Fatalf("retry=%v want=%v", got, reset)
			}
			if routingQuotaExhausted(current, reset, "model") {
				t.Fatal("duration-only frame lost reset")
			}
		})
	}
}
