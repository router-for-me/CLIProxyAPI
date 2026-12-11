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

func TestRoutingQuotaHistoryPreservesPostDenialMetadata(t *testing.T) {
	for _, duration := range []bool{false, true} {
		t.Run(fmt.Sprint(duration), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				base := time.Now()
				reset := base.Add(time.Hour)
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
				original := poolTestHeaders("X-Codex-", 20, base.Add(30*time.Second))
				if duration {
					original.Del("X-Codex-Primary-Window-Minutes")
				}
				internallogging.SetResponseHeadersAt(ctx, original, base)
				m.applyRoutingQuota(full, original, base)
				time.Sleep(20 * time.Second)
				denial := http.Header{"X-Codex-Allowed": {"false"}}
				internallogging.MergeResponseHeaders(ctx, denial)
				m.applyRoutingQuota(full, denial, time.Now())
				time.Sleep(5 * time.Second)
				metadata := http.Header{"X-Codex-Primary-Reset-At": {fmt.Sprint(reset.Unix())}}
				if duration {
					metadata.Set("X-Codex-Primary-Window-Minutes", "10080")
				}
				internallogging.MergeResponseHeaders(ctx, metadata)
				m.applyRoutingQuota(full, metadata, time.Now())
				time.Sleep(15 * time.Second)
				complete := poolTestHeaders("X-Codex-", 20, reset)
				internallogging.MergeResponseHeaders(ctx, complete)
				m.applyRoutingQuota(full, complete, time.Now())
				m.MarkResult(ctx, Result{AuthID: compacted.ID, Provider: "codex", Model: "model", Error: &Error{HTTPStatus: 500, Message: "failed turn"}})
				a, _ := m.GetByID(full.ID)
				b, _ := m.GetByID(compacted.ID)
				wantRetry := routingQuotaRetryAt(context.Background(), a, time.Now(), "model")
				for _, auth := range []*Auth{a, b} {
					if !routingQuotaExhausted(auth, time.Now(), "model") {
						t.Fatal("post-denial correction lost")
					}
					if got := routingQuotaRetryAt(context.Background(), auth, time.Now(), "model"); !got.Equal(wantRetry) {
						t.Fatalf("retry=%v want=%v", got, wantRetry)
					}
				}
			})
		})
	}
}

func TestRoutingQuotaFreshDurationOutlivesExpiredUsage(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		t.Run(fmt.Sprint(reverse), func(t *testing.T) {
			base := time.Now().Truncate(time.Second).Add(-48 * time.Minute)
			m := NewManager(nil, &EarliestResetSelector{}, nil)
			a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
			if err != nil {
				t.Fatal(err)
			}
			old := poolTestHeaders("X-Codex-", 20, base.Add(2*time.Hour))
			old.Del("X-Codex-Primary-Window-Minutes")
			frames := []struct {
				h  http.Header
				at time.Time
			}{{old, base}, {http.Header{"X-Codex-Primary-Window-Minutes": {"10080"}}, base.Add(46 * time.Minute)}}
			if reverse {
				frames[0], frames[1] = frames[1], frames[0]
			}
			frames = append(frames, struct {
				h  http.Header
				at time.Time
			}{old, base.Add(48 * time.Minute)})
			for _, frame := range frames {
				ctx := internallogging.WithResponseHeadersHolder(context.Background())
				internallogging.SetResponseHeadersAt(ctx, frame.h, frame.at)
				m.MarkResult(ctx, Result{AuthID: a.ID, Provider: "codex", Model: "model", Success: true})
			}
			current, _ := m.GetByID(a.ID)
			if got := routingResetForAuth(current, base.Add(48*time.Minute), "model"); got.rank != 1 {
				t.Fatalf("weekly duration lost: %+v", got)
			}
		})
	}
}
