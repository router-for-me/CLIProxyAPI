package auth

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
)

func TestRoutingQuotaDurationMetadataRetainsUsage(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		for _, withReset := range []bool{false, true} {
			for _, websocket := range []bool{false, true} {
				if websocket && reverse {
					continue
				}
				t.Run(fmt.Sprintf("reverse=%v/reset=%v/ws=%v", reverse, withReset, websocket), func(t *testing.T) {
					now := time.Now().Truncate(time.Second)
					reset := now.Add(time.Hour)
					usage := http.Header{"X-Codex-Primary-Used-Percent": {"20"}, "X-Codex-Primary-Reset-At": {fmt.Sprint(reset.Unix())}}
					metadata := http.Header{"X-Codex-Primary-Window-Minutes": {"10080"}}
					if withReset {
						metadata.Set("X-Codex-Primary-Reset-At", fmt.Sprint(reset.Unix()))
					}
					m := NewManager(nil, &EarliestResetSelector{}, nil)
					a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
					if err != nil {
						t.Fatal(err)
					}
					frames := []http.Header{usage, metadata}
					receipts := []time.Time{now.Add(-44 * time.Minute), now.Add(-time.Second)}
					if reverse {
						frames[0], frames[1] = frames[1], frames[0]
						receipts[0], receipts[1] = receipts[1], receipts[0]
					}
					for i, h := range frames {
						ctx := internallogging.WithResponseHeadersHolder(context.Background())
						if websocket {
							// Replay duration-only metadata in a holder also containing old usage.
							internallogging.SetResponseHeadersAt(ctx, usage, now.Add(-44*time.Minute))
							if i == 0 {
								continue
							}
							internallogging.MergeResponseHeaders(ctx, metadata)
						} else {
							internallogging.SetResponseHeadersAt(ctx, h, receipts[i])
						}
						m.MarkResult(ctx, Result{AuthID: a.ID, Provider: "codex", Model: "model", Success: true})
					}
					current, _ := m.GetByID(a.ID)
					choice := routingResetForAuth(current, now, "model")
					if choice.rank != 1 || !choice.at.Equal(reset) {
						t.Fatalf("weekly metadata lost: %+v", choice)
					}
					if snapshot := routingSnapshotForAuth(current, now.Add(time.Minute), "model"); snapshot != nil && len(snapshot.Windows) > 0 && snapshot.Windows[0].RemainingFraction != nil {
						t.Fatal("duration metadata refreshed usage age")
					}
					ctx := internallogging.WithResponseHeadersHolder(context.Background())
					internallogging.SetResponseHeadersAt(ctx, usage, now.Add(2*time.Minute))
					m.MarkResult(ctx, Result{AuthID: a.ID, Provider: "codex", Model: "model", Success: true})
					current, _ = m.GetByID(a.ID)
					if got := routingResetForAuth(current, now.Add(2*time.Minute), "model"); got.rank != 1 {
						t.Fatalf("fresh duration lost after old usage expired: %+v", got)
					}
				})
			}
		}
	}
}
