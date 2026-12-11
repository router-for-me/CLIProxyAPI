package auth

import (
	"context"
	"fmt"
	"testing"
	"time"

	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
)

func TestRoutingQuotaDerivedResetKeepsSourceReceipt(t *testing.T) {
	for _, prefix := range []string{"X-Codex-", "X-Codex-Bengalfox-", "X-Codex-Additional-Gpt-5.3-Codex-Spark-"} {
		t.Run(prefix, func(t *testing.T) {
			m := NewManager(nil, &EarliestResetSelector{}, nil)
			a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
			if err != nil {
				t.Fatal(err)
			}
			model := "gpt-5.3-codex"
			if prefix != "X-Codex-" {
				model += "-spark"
			}
			now := time.Now().Truncate(time.Second)
			received := now.Add(-time.Minute)
			headers := poolTestHeaders(prefix, 100, now.Add(time.Hour))
			headers.Del(prefix + "Primary-Reset-At")
			headers.Set(prefix+"Primary-Reset-After-Seconds", "1800")
			headers.Set(prefix+"Limit-Name", model)
			turn := internallogging.WithResponseHeadersHolder(context.Background())
			internallogging.SetResponseHeadersAt(turn, headers, received)
			internallogging.MergeResponseHeaders(turn, secondaryTestHeaders(prefix, 20, now.Add(24*time.Hour)))
			m.MarkResult(turn, Result{AuthID: a.ID, Provider: "codex", Model: model, Success: true})
			current, _ := m.GetByID(a.ID)
			if !routingQuotaExhausted(current, now, model) {
				t.Fatal("later secondary dropped exhausted relative primary")
			}
			selected := routingQuotaAuthForModel(current, model)
			if selected == nil {
				t.Fatal("quota missing")
			}
			selectedPrefix := codexRoutingQuotaPrefix(selected, model)
			if at := routingQuotaComponentAt(selected.Quota, selectedPrefix+"Primary-"); !at.Equal(received) {
				t.Fatalf("primary receipt=%v want %v", at, received)
			}
			if got := routingQuotaRetryAt(context.Background(), current, now, model); !got.Equal(received.Add(30 * time.Minute)) {
				t.Fatalf("retry=%v want anchored relative reset", got)
			}
		})
	}
}

func TestRoutingQuotaFreshDenialIgnoresAlreadyResetWindows(t *testing.T) {
	for _, flag := range []string{"Allowed", "Limit-Reached"} {
		for _, sibling := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/sibling=%v", flag, sibling), func(t *testing.T) {
				now := time.Now().Truncate(time.Second)
				headers := poolTestHeaders("X-Codex-", 100, now.Add(-time.Minute))
				receipts := make(map[string]time.Time)
				for key := range headers {
					receipts[key] = now.Add(-2 * time.Minute)
				}
				if sibling {
					for key, vals := range secondaryTestHeaders("X-Codex-", 20, now.Add(24*time.Hour)) {
						headers[key] = vals
						receipts[key] = now.Add(-2 * time.Minute)
					}
				}
				value := "false"
				if flag == "Limit-Reached" {
					value = "true"
				}
				headers.Set("X-Codex-"+flag, value)
				receipts["X-Codex-"+flag] = now
				q := QuotaState{}
				q.ObserveResponseHeadersForProvider("codex", headers, now)
				q.recordCodexPoolReceipts(receipts)
				a := &Auth{Provider: "codex", Status: StatusActive, Quota: q}
				if !routingQuotaExhausted(a, now, "gpt-5.3-codex") {
					t.Fatal("historical reset suppressed fresh denial")
				}
				retry := routingQuotaRetryAt(context.Background(), a, now, "gpt-5.3-codex")
				if !retry.After(now) {
					t.Fatal("fresh denial has no future retry")
				}
				if routingQuotaExhausted(a, retry, "gpt-5.3-codex") {
					t.Fatal("still blocked at advertised retry")
				}
			})
		}
	}
}
