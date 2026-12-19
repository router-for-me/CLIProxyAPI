package executor

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestAntigravityNotFoundCooldownShortenedBelowRetryCeiling(t *testing.T) {
	t.Run("default_and_header_retry_after", func(t *testing.T) {
		body := []byte(`{"error":{"code":404,"message":"Requested entity was not found.","status":"NOT_FOUND"}}`)
		errDefault := newAntigravityStatusErrWithHeaders(http.StatusNotFound, nil, body)
		got := errDefault.RetryAfter()
		if got == nil || *got != antigravityNotFoundCooldown {
			t.Fatalf("default 404 RetryAfter() = %v, want %v", got, antigravityNotFoundCooldown)
		}
		if *got > 240*time.Second {
			t.Fatalf("antigravityNotFoundCooldown = %v exceeds 240s retry delay ceiling", *got)
		}

		headers := http.Header{"Retry-After": []string{"45"}}
		errHeader := newAntigravityStatusErrWithHeaders(http.StatusNotFound, headers, body)
		gotHeader := errHeader.RetryAfter()
		if gotHeader == nil || *gotHeader != 45*time.Second {
			t.Fatalf("header 404 RetryAfter() = %v, want 45s", gotHeader)
		}
	})

	t.Run("manager_records_short_cooldown_and_fails_over", func(t *testing.T) {
		previous := cliproxyauth.QuotaCooldownDisabledForAuth(nil)
		cliproxyauth.SetQuotaCooldownDisabled(false)
		t.Cleanup(func() { cliproxyauth.SetQuotaCooldownDisabled(previous) })

		var failCalls, okCalls int
		failServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			failCalls++
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":404,"message":"Requested entity was not found.","status":"NOT_FOUND"}}`))
		}))
		defer failServer.Close()

		okServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			okCalls++
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}}`))
		}))
		defer okServer.Close()

		cfg := &config.Config{}
		manager := cliproxyauth.NewManager(nil, &cliproxyauth.RoundRobinSelector{}, nil)
		manager.SetConfig(cfg)
		manager.RegisterExecutor(NewAntigravityExecutor(cfg))

		newAuth := func(id, baseURL string, priority int) *cliproxyauth.Auth {
			a := &cliproxyauth.Auth{
				ID:       id,
				Provider: "antigravity",
				Metadata: map[string]any{
					"access_token": "tok-" + id,
					"project_id":   "proj-" + id,
					"expired":      time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
					"priority":     priority,
				},
				Attributes: map[string]string{
					"base_url": baseURL,
					"priority": strconv.Itoa(priority),
				},
			}
			cliproxyauth.StoreAntigravityModelCatalogFull(t.Context(), a,
				map[string]string{"gemini-4-neon-medium": "MODEL_GEMINI_4_NEON_MEDIUM"},
				nil, nil, nil, nil, nil,
			)
			reg, errReg := manager.Register(context.Background(), a)
			if errReg != nil {
				t.Fatal(errReg)
			}
			registry.GetGlobalRegistry().RegisterClient(reg.ID, "antigravity", []*registry.ModelInfo{{ID: "gemini-4-neon-medium"}})
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(reg.ID) })
			return reg
		}

		failAuth := newAuth("ag-404-primary", failServer.URL, 20)
		_ = newAuth("ag-404-backup", okServer.URL, 10)

		req := cliproxyexecutor.Request{
			Model:   "gemini-4-neon-medium",
			Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
		}
		_, errExec := manager.Execute(context.Background(), []string{"antigravity"}, req, cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FromString("gemini"),
		})
		if errExec != nil {
			t.Fatalf("Execute() error = %v, want failover to backup auth", errExec)
		}
		if failCalls != 1 || okCalls != 1 {
			t.Fatalf("calls = (fail=%d, ok=%d), want (1, 1)", failCalls, okCalls)
		}

		updated, ok := manager.GetByID(failAuth.ID)
		if !ok || updated == nil {
			t.Fatal("expected primary auth to remain registered")
		}
		state := updated.ModelStates["gemini-4-neon-medium"]
		if state == nil || !state.Unavailable {
			t.Fatalf("expected primary model state to be unavailable, got %#v", state)
		}
		remaining := time.Until(state.NextRetryAfter)
		if remaining < time.Minute || remaining > 3*time.Minute {
			t.Fatalf("expected short ~2m cooldown for Antigravity 404, got remaining=%v", remaining)
		}
	})
}
