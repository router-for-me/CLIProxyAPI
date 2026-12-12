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

func TestRoutingQuotaAbsoluteResetHistoryFormats(t *testing.T) {
	for _, format := range []string{"integer", "fractional", "rfc3339", "http-date"} {
		for _, compact := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/compact=%v", format, compact), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					base := time.Now()
					target := base.Add(time.Hour)
					raw := fmt.Sprint(target.Unix())
					switch format {
					case "fractional":
						target = target.Add(125 * time.Millisecond)
						raw = fmt.Sprintf("%d.125", target.Unix())
					case "rfc3339":
						target = target.Add(125 * time.Millisecond)
						raw = target.Format(time.RFC3339Nano)
					case "http-date":
						raw = target.UTC().Format(http.TimeFormat)
					}
					m := NewManager(nil, &EarliestResetSelector{}, nil)
					a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
					if err != nil {
						t.Fatal(err)
					}
					ctx := internallogging.WithResponseHeadersHolder(context.Background())
					publish := func() {
						m.MarkResult(ctx, Result{AuthID: a.ID, Provider: "codex", Model: "model", Error: &Error{HTTPStatus: 500, Message: "failed turn"}})
					}
					internallogging.SetResponseHeadersAt(ctx, poolTestHeaders("X-Codex-", 100, base.Add(30*time.Second)), base)
					if !compact {
						publish()
					}
					for range 2 {
						time.Sleep(20 * time.Second)
						headers := http.Header{"X-Codex-Primary-Reset-At": {raw}}
						if compact {
							internallogging.MergeResponseHeaders(ctx, headers)
						} else {
							ctx = internallogging.WithResponseHeadersHolder(context.Background())
							internallogging.SetResponseHeadersAt(ctx, headers, time.Now())
							publish()
						}
					}
					if compact {
						publish()
					}
					current, _ := m.GetByID(a.ID)
					at := base.Add(75 * time.Second)
					if !routingQuotaExhausted(current, at, "model") {
						t.Fatal("absolute metadata was lost during compaction")
					}
					if got := routingResetForAuth(current, at, "model"); !got.at.Equal(target) {
						t.Fatalf("reset=%v want=%v", got.at, target)
					}
				})
			})
		}
	}
}

func TestRoutingQuotaAbsoluteResetKeepsReceiptPrecedence(t *testing.T) {
	for _, format := range []string{"integer", "fractional", "rfc3339", "http-date"} {
		t.Run(format, func(t *testing.T) {
			base := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
			reset := base.Add(time.Hour)
			raw := fmt.Sprint(reset.Unix())
			switch format {
			case "fractional":
				raw = fmt.Sprintf("%d.125", reset.Unix())
			case "rfc3339":
				raw = reset.Format(time.RFC3339Nano)
			case "http-date":
				raw = reset.Format(http.TimeFormat)
			}
			absolute, relative := "X-Codex-Primary-Reset-At", "X-Codex-Primary-Reset-After-Seconds"
			headers := http.Header{absolute: {raw}, relative: {"60"}}
			receipts := map[string]time.Time{absolute: base.Add(10 * time.Second), relative: base}
			out := routingAbsoluteResetHeaders(headers, receipts)
			if out.Get(absolute) != raw || !receipts[absolute].Equal(base.Add(10*time.Second)) {
				t.Fatal("older relative metadata replaced a newer absolute reset")
			}
			receipts[relative] = base.Add(20 * time.Second)
			out = routingAbsoluteResetHeaders(headers, receipts)
			if out.Get(absolute) != fmt.Sprint(base.Add(80*time.Second).Unix()) || !receipts[absolute].Equal(receipts[relative]) {
				t.Fatal("newer relative metadata did not replace an older absolute reset")
			}
		})
	}
}
