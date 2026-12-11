package auth

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestRoutingQuotaModelLessCodexReconcilesUnscopedPools(t *testing.T) {
	for _, firstScoped := range []bool{false, true} {
		for _, lastScoped := range []bool{false, true} {
			t.Run(fmt.Sprintf("firstScoped=%v/lastScoped=%v", firstScoped, lastScoped), func(t *testing.T) {
				m := NewManager(nil, &EarliestResetSelector{}, nil)
				m.RegisterExecutor(schedulerTestExecutor{provider: "codex"})
				a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
				if err != nil {
					t.Fatal(err)
				}
				record := func(headers http.Header, scoped bool) {
					cfg := &internalconfig.Config{}
					cfg.Codex.ModelLevelCooling = scoped
					m.SetConfig(cfg)
					ctx := internallogging.WithResponseHeadersHolder(context.Background())
					internallogging.SetResponseHeaders(ctx, headers)
					m.MarkResult(ctx, Result{AuthID: a.ID, Provider: "codex", Model: "model", Success: true})
				}
				record(poolTestHeaders("X-Codex-", 100, time.Now().Add(time.Hour)), firstScoped)
				record(secondaryTestHeaders("X-Codex-", 20, time.Now().Add(24*time.Hour)), lastScoped)
				_, err = m.SelectAuth(context.Background(), "codex", "", cliproxyexecutor.Options{})
				if (err != nil) == firstScoped {
					t.Fatalf("model-less selection err=%v; exhausted global scope=%v", err, !firstScoped)
				}
			})
		}
	}
}

func TestRoutingQuotaClaudeResetTimestampFormats(t *testing.T) {
	for _, window := range []string{"5h", "7d"} {
		for _, format := range []string{"unix", "fraction", "rfc3339", "http-date"} {
			t.Run(window+"/"+format, func(t *testing.T) {
				reset := time.Now().Truncate(time.Second).Add(30 * time.Second)
				raw := fmt.Sprint(reset.Unix())
				switch format {
				case "fraction":
					raw = fmt.Sprintf("%d.5", reset.Unix())
					reset = reset.Add(500 * time.Millisecond)
				case "rfc3339":
					reset = reset.Add(500 * time.Millisecond)
					raw = reset.Format(time.RFC3339Nano)
				case "http-date":
					raw = reset.UTC().Format(http.TimeFormat)
				}
				m := NewManager(nil, &EarliestResetSelector{}, nil)
				a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "claude", Status: StatusActive})
				if err != nil {
					t.Fatal(err)
				}
				prefix := "Anthropic-Ratelimit-Unified-" + window + "-"
				ctx := internallogging.WithResponseHeadersHolder(context.Background())
				internallogging.SetResponseHeaders(ctx, http.Header{prefix + "Status": {"rejected"}, prefix + "Reset": {raw}})
				m.MarkResult(ctx, Result{AuthID: a.ID, Provider: "claude", Model: "model", Success: true})
				current, _ := m.GetByID(a.ID)
				if got := routingQuotaRetryAt(context.Background(), current, time.Now(), "model"); !got.Equal(reset) {
					t.Fatalf("retry=%v want=%v for %q", got, reset, raw)
				}
				if routingQuotaExhausted(current, reset, "model") {
					t.Fatal("parsed deadline did not release quota")
				}
			})
		}
	}
}
