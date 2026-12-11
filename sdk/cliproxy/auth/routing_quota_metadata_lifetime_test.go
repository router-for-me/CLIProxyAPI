package auth

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
)

func TestRoutingQuotaLateResetCorrectionRestoresUsage(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		for _, ordered := range []bool{false, true} {
			for _, denied := range []bool{false, true} {
				if provider == "claude" && denied {
					continue
				}
				t.Run(fmt.Sprintf("%s/ordered=%v/denied=%v", provider, ordered, denied), func(t *testing.T) {
					base := time.Now().Truncate(time.Second).Add(-time.Minute)
					old := poolTestHeaders("X-Codex-", 100, base.Add(30*time.Second))
					if denied {
						old = poolTestHeaders("X-Codex-", 20, base.Add(30*time.Second))
						old.Set("X-Codex-Allowed", "false")
					}
					metadata := http.Header{"X-Codex-Primary-Reset-At": {fmt.Sprint(base.Add(time.Hour).Unix())}}
					if provider == "claude" {
						old = http.Header{"Anthropic-Ratelimit-Unified-5h-Status": {"rejected"}, "Anthropic-Ratelimit-Unified-5h-Reset": {fmt.Sprint(base.Add(30 * time.Second).Unix())}}
						metadata = http.Header{"Anthropic-Ratelimit-Unified-5h-Reset": {fmt.Sprint(base.Add(time.Hour).Unix())}}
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
						record(metadata, base.Add(20*time.Second))
						record(metadata, base.Add(40*time.Second))
					} else {
						record(metadata, base.Add(40*time.Second))
						record(metadata, base.Add(20*time.Second))
					}
					current, _ := m.GetByID(a.ID)
					if !routingQuotaExhausted(current, base.Add(40*time.Second), "model") {
						t.Fatal("late correction could not recover displaced exhaustion")
					}
				})
			}
		}
	}
}

func TestRoutingQuotaFreshResetOutlivesUsage(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		t.Run(provider, func(t *testing.T) {
			base := time.Now().Truncate(time.Second).Add(-46 * time.Minute)
			reset := base.Add(time.Hour)
			old := poolTestHeaders("X-Codex-", 20, reset)
			metadata := http.Header{"X-Codex-Primary-Reset-At": {fmt.Sprint(reset.Unix())}}
			if provider == "claude" {
				old = http.Header{"Anthropic-Ratelimit-Unified-5h-Utilization": {"0.2"}, "Anthropic-Ratelimit-Unified-5h-Reset": {fmt.Sprint(reset.Unix())}}
				metadata = http.Header{"Anthropic-Ratelimit-Unified-5h-Reset": {fmt.Sprint(reset.Unix())}}
			}
			m := NewManager(nil, &EarliestResetSelector{}, nil)
			a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: provider, Status: StatusActive})
			if err != nil {
				t.Fatal(err)
			}
			for _, frame := range []struct {
				h  http.Header
				at time.Time
			}{{old, base}, {metadata, base.Add(44 * time.Minute)}} {
				ctx := internallogging.WithResponseHeadersHolder(context.Background())
				internallogging.SetResponseHeadersAt(ctx, frame.h, frame.at)
				m.MarkResult(ctx, Result{AuthID: a.ID, Provider: provider, Model: "model", Success: true})
			}
			current, _ := m.GetByID(a.ID)
			if got := routingResetForAuth(current, base.Add(46*time.Minute), "model"); !got.at.Equal(reset) {
				t.Fatalf("reset=%v want=%v", got.at, reset)
			}
			for _, w := range routingSnapshotForAuth(current, base.Add(46*time.Minute), "model").Windows {
				if w.RemainingFraction != nil {
					t.Fatal("reset confirmation refreshed usage")
				}
			}
		})
	}
}

func TestRoutingQuotaStaleResetMetadataCannotReleaseFreshExhaustion(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		for _, reverse := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/reverse=%v", provider, reverse), func(t *testing.T) {
				base := time.Now().Truncate(time.Second).Add(-46 * time.Minute)
				reset := base.Add(time.Hour)
				metadata := http.Header{"X-Codex-Primary-Reset-At": {fmt.Sprint(reset.Unix())}, "X-Codex-Primary-Window-Minutes": {"300"}}
				usage := http.Header{"X-Codex-Primary-Used-Percent": {"100"}}
				if provider == "claude" {
					metadata = http.Header{"Anthropic-Ratelimit-Unified-5h-Reset": {fmt.Sprint(reset.Unix())}}
					usage = http.Header{"Anthropic-Ratelimit-Unified-5h-Status": {"rejected"}}
				}
				m := NewManager(nil, &EarliestResetSelector{}, nil)
				a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: provider, Status: StatusActive})
				if err != nil {
					t.Fatal(err)
				}
				frames := []struct {
					h  http.Header
					at time.Time
				}{{metadata, base}, {usage, base.Add(46 * time.Minute)}}
				if reverse {
					frames[0], frames[1] = frames[1], frames[0]
				}
				for _, frame := range frames {
					ctx := internallogging.WithResponseHeadersHolder(context.Background())
					internallogging.SetResponseHeadersAt(ctx, frame.h, frame.at)
					m.MarkResult(ctx, Result{AuthID: a.ID, Provider: provider, Model: "model", Success: true})
				}
				current, _ := m.GetByID(a.ID)
				if !routingQuotaExhausted(current, reset, "model") {
					t.Fatal("expired metadata released fresh exhaustion")
				}
			})
		}
	}
}
