package executor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/googleultra"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/constant"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const testGoogleUltraMonthlyAllowance429Body = `{"error":{"message":"You've reached your monthly Google AI Ultra allowance in third-party apps. Switch to a Gemini API key (https://aistudio.google.com/apikey) or wait for it to reset.","code":"RESOURCE_EXHAUSTED"}}`

func TestGoogleUltraMonthlyAllowance429_CredentialScopedAndResetCooldown(t *testing.T) {
	resetAt := time.Now().UTC().Add(16 * 24 * time.Hour).Truncate(time.Second)

	for _, streamMode := range []bool{false, true} {
		name := "non_stream"
		if streamMode {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			var usageCalls atomic.Int32
			var usageHeaders http.Header
			var usagePath string

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/v1beta/interactions:createPerUserQuota":
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusTooManyRequests)
					_, _ = w.Write([]byte(testGoogleUltraMonthlyAllowance429Body))
				case r.Method == http.MethodGet && r.URL.Path == "/v1alpha:getUsagePerUserQuota":
					usageCalls.Add(1)
					usagePath = r.URL.Path
					usageHeaders = r.Header.Clone()
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = fmt.Fprintf(w, `{"remainingPercentage":0,"resetTime":%q}`, resetAt.Format(time.RFC3339))
				default:
					http.Error(w, "unexpected path: "+r.URL.Path, http.StatusNotFound)
				}
			}))
			defer srv.Close()

			exec := NewGoogleUltraExecutor(testGoogleUltraExecutorConfig())
			auth := &cliproxyauth.Auth{
				ID:       "gu-monthly-" + name,
				Provider: constant.GoogleUltra,
				Attributes: map[string]string{
					"base_url":              srv.URL + "/v1beta",
					"header:X-Goog-Api-Key": "must-strip",
					"header:DPoP":           "must-strip",
				},
				Metadata: map[string]any{
					"access_token": "ultra-tok-monthly",
				},
			}
			req := cliproxyexecutor.Request{
				Model:   "gemini-4-neon",
				Payload: []byte(`{"model":"gemini-4-neon","input":[{"type":"user_input","content":[{"type":"text","text":"hi"}]}]}`),
			}
			opts := cliproxyexecutor.Options{
				SourceFormat: sdktranslator.FormatInteractions,
				Headers: http.Header{
					"X-Goog-User-Project": []string{"must-strip"},
				},
			}

			var errExec error
			if streamMode {
				_, errExec = exec.ExecuteStream(context.Background(), auth, req, opts)
			} else {
				_, errExec = exec.Execute(context.Background(), auth, req, opts)
			}
			if errExec == nil {
				t.Fatal("expected HTTP 429 error, got nil")
			}

			var se statusErr
			if !errors.As(errExec, &se) {
				t.Fatalf("expected statusErr, got %T: %v", errExec, errExec)
			}
			if se.StatusCode() != http.StatusTooManyRequests {
				t.Fatalf("StatusCode() = %d, want 429", se.StatusCode())
			}
			if !se.IsCredentialScoped() {
				t.Fatalf("IsCredentialScoped() = false, want true for monthly allowance exhaustion")
			}
			retryAfter := se.RetryAfter()
			if retryAfter == nil {
				t.Fatalf("RetryAfter() = nil, want duration derived from resetTime (%s)", resetAt.Format(time.RFC3339))
			}
			expectedDelay := time.Until(resetAt)
			if diff := (*retryAfter - expectedDelay).Abs(); diff > 10*time.Second {
				t.Fatalf("RetryAfter() = %v, want ~%v (diff=%v)", *retryAfter, expectedDelay, diff)
			}
			if got := usageCalls.Load(); got != 1 {
				t.Fatalf("usage endpoint calls = %d, want 1", got)
			}
			if usagePath != "/v1alpha:getUsagePerUserQuota" {
				t.Fatalf("usage path = %q, want /v1alpha:getUsagePerUserQuota", usagePath)
			}
			if gotAuth := usageHeaders.Get("Authorization"); gotAuth != "Bearer ultra-tok-monthly" {
				t.Fatalf("usage Authorization = %q, want Bearer ultra-tok-monthly", gotAuth)
			}
			if gotAccept := usageHeaders.Get("Accept"); gotAccept != "application/json" {
				t.Fatalf("usage Accept = %q, want application/json", gotAccept)
			}
			if gotUA := usageHeaders.Get("User-Agent"); gotUA != "custom-ultra/9.9.9" {
				t.Fatalf("usage User-Agent = %q, want custom-ultra/9.9.9", gotUA)
			}
			if usageHeaders.Get("DPoP") != "" || usageHeaders.Get("X-Goog-Api-Key") != "" || usageHeaders.Get("X-Goog-User-Project") != "" {
				t.Fatalf("sensitive/forbidden headers leaked to usage probe: %v", usageHeaders)
			}
		})
	}
}

func TestGoogleUltraMonthlyAllowance429_ManagerCoolsAllSiblingModelsUntilReset(t *testing.T) {
	resetAt := time.Now().UTC().Add(16 * 24 * time.Hour).Truncate(time.Second)

	var exhaustedInferenceCalls atomic.Int32
	var exhaustedUsageCalls atomic.Int32
	exhaustedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1beta/interactions:createPerUserQuota":
			exhaustedInferenceCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(testGoogleUltraMonthlyAllowance429Body))
		case r.Method == http.MethodGet && r.URL.Path == "/v1alpha:getUsagePerUserQuota":
			exhaustedUsageCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprintf(w, `{"remainingPercentage":0,"resetTime":%q}`, resetAt.Format(time.RFC3339))
		default:
			http.Error(w, "unexpected path: "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer exhaustedSrv.Close()

	var healthyInferenceCalls atomic.Int32
	healthySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1beta/interactions:createPerUserQuota" {
			http.Error(w, "unexpected path: "+r.URL.Path, http.StatusNotFound)
			return
		}
		healthyInferenceCalls.Add(1)
		body, _ := io.ReadAll(r.Body)
		model := "gemini-4-hydrogen"
		if strings.Contains(string(body), "gemini-4-neon") {
			model = "gemini-4-neon"
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, `{"id":"int_ok","status":"completed","model":%q,"steps":[{"type":"model_output","content":[{"type":"text","text":"healthy ok"}]}]}`, model)
	}))
	defer healthySrv.Close()

	cfg := testGoogleUltraExecutorConfig()
	cfg.DisableCooling = false
	manager := cliproxyauth.NewManager(nil, nil, nil)
	manager.SetConfig(cfg)
	manager.SetRetryConfig(0, 0, 0)
	manager.RegisterExecutor(NewGoogleUltraExecutor(cfg))

	authExhausted := &cliproxyauth.Auth{
		ID:         uuid.NewString() + "-gu-exhausted",
		Provider:   constant.GoogleUltra,
		Attributes: map[string]string{"base_url": exhaustedSrv.URL},
		Metadata:   map[string]any{"access_token": "tok-exhausted"},
	}
	authHealthy := &cliproxyauth.Auth{
		ID:         uuid.NewString() + "-gu-healthy",
		Provider:   constant.GoogleUltra,
		Attributes: map[string]string{"base_url": healthySrv.URL},
		Metadata:   map[string]any{"access_token": "tok-healthy"},
	}

	reg := registry.GetGlobalRegistry()
	models := []*registry.ModelInfo{{ID: "gemini-4-neon"}, {ID: "gemini-4-hydrogen"}}
	reg.RegisterClient(authExhausted.ID, constant.GoogleUltra, models)
	t.Cleanup(func() { reg.UnregisterClient(authExhausted.ID) })
	if _, errReg := manager.Register(context.Background(), authExhausted); errReg != nil {
		t.Fatalf("register exhausted auth: %v", errReg)
	}

	// 1. Trigger monthly allowance exhaustion on gemini-4-neon with sole credential first.
	_, errNeon := manager.Execute(context.Background(), []string{constant.GoogleUltra}, cliproxyexecutor.Request{
		Model:   "gemini-4-neon",
		Payload: []byte(`{"model":"gemini-4-neon","input":[{"type":"user_input","content":[{"type":"text","text":"hi"}]}]}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatInteractions})
	if errNeon == nil {
		t.Fatal("expected neon request to fail on exhausted credential")
	}
	if got := exhaustedInferenceCalls.Load(); got != 1 {
		t.Fatalf("exhausted inference calls = %d, want 1", got)
	}
	if got := exhaustedUsageCalls.Load(); got != 1 {
		t.Fatalf("exhausted usage calls = %d, want 1", got)
	}

	stored, ok := manager.GetByID(authExhausted.ID)
	if !ok || stored == nil {
		t.Fatal("exhausted auth not found in manager")
	}
	if !stored.Quota.Exceeded || stored.Quota.Reason != "credential_quota" {
		t.Fatalf("stored.Quota = %+v, want Exceeded=true Reason=credential_quota", stored.Quota)
	}
	if diff := stored.Quota.NextRecoverAt.Sub(resetAt).Abs(); diff > 10*time.Second {
		t.Fatalf("stored.Quota.NextRecoverAt = %v, want ~%v (diff=%v)", stored.Quota.NextRecoverAt, resetAt, diff)
	}

	// 2. Register a second healthy credential and request sibling model gemini-4-hydrogen.
	// The exhausted credential must NOT be selected for the sibling model.
	reg.RegisterClient(authHealthy.ID, constant.GoogleUltra, models)
	t.Cleanup(func() { reg.UnregisterClient(authHealthy.ID) })
	if _, errReg := manager.Register(context.Background(), authHealthy); errReg != nil {
		t.Fatalf("register healthy auth: %v", errReg)
	}

	for i := 0; i < 3; i++ {
		_, errHydrogen := manager.Execute(context.Background(), []string{constant.GoogleUltra}, cliproxyexecutor.Request{
			Model:   "gemini-4-hydrogen",
			Payload: []byte(`{"model":"gemini-4-hydrogen","input":[{"type":"user_input","content":[{"type":"text","text":"sibling"}]}]}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatInteractions})
		if errHydrogen != nil {
			t.Fatalf("sibling model request %d failed: %v", i, errHydrogen)
		}
	}
	if got := exhaustedInferenceCalls.Load(); got != 1 {
		t.Fatalf("exhausted credential received sibling model traffic: inference calls = %d, want 1", got)
	}
	if got := healthyInferenceCalls.Load(); got != 3 {
		t.Fatalf("healthy credential inference calls = %d, want 3", got)
	}
}

func TestGoogleUltraMonthlyAllowance429_InBandStreamAndJSONResourceExhausted(t *testing.T) {
	resetAt := time.Now().UTC().Add(10 * 24 * time.Hour).Truncate(time.Second)

	t.Run("sse_error_event", func(t *testing.T) {
		var usageCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/v1beta/interactions:createPerUserQuota":
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`data: {"event_type":"error","error":{"code":"RESOURCE_EXHAUSTED","message":"You've reached your monthly Google AI Ultra allowance in third-party apps. Switch to a Gemini API key (https://aistudio.google.com/apikey) or wait for it to reset."}}` + "\n\n"))
			case r.Method == http.MethodGet && r.URL.Path == "/v1alpha:getUsagePerUserQuota":
				usageCalls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = fmt.Fprintf(w, `{"remainingPercentage":0,"resetTime":%q}`, resetAt.Format(time.RFC3339))
			default:
				http.Error(w, "unexpected path: "+r.URL.Path, http.StatusNotFound)
			}
		}))
		defer srv.Close()

		exec := NewGoogleUltraExecutor(testGoogleUltraExecutorConfig())
		auth := &cliproxyauth.Auth{
			ID:         "gu-sse-monthly",
			Provider:   constant.GoogleUltra,
			Attributes: map[string]string{"base_url": srv.URL},
			Metadata:   map[string]any{"access_token": "tok-sse-monthly"},
		}
		res, errStream := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "gemini-4-neon",
			Payload: []byte(`{"model":"gemini-4-neon","input":[{"type":"user_input","content":[{"type":"text","text":"hi"}]}]}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatInteractions})
		if errStream != nil {
			t.Fatalf("ExecuteStream returned immediate error: %v", errStream)
		}
		var chunkErr error
		for chunk := range res.Chunks {
			if chunk.Err != nil {
				chunkErr = chunk.Err
			}
		}
		var se statusErr
		if !errors.As(chunkErr, &se) {
			t.Fatalf("expected statusErr from SSE chunk, got %T: %v", chunkErr, chunkErr)
		}
		if se.StatusCode() != http.StatusTooManyRequests || !se.IsCredentialScoped() || se.RetryAfter() == nil {
			t.Fatalf("SSE monthly 429 statusErr = (code=%d cred=%v retry=%v), want (429, true, non-nil)", se.StatusCode(), se.IsCredentialScoped(), se.RetryAfter())
		}
		if usageCalls.Load() != 1 {
			t.Fatalf("usage calls = %d, want 1", usageCalls.Load())
		}
	})

	t.Run("json_200_error_object", func(t *testing.T) {
		var usageCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/v1beta/interactions:createPerUserQuota":
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(testGoogleUltraMonthlyAllowance429Body))
			case r.Method == http.MethodGet && r.URL.Path == "/v1alpha:getUsagePerUserQuota":
				usageCalls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = fmt.Fprintf(w, `{"remainingPercentage":0,"resetTime":%q}`, resetAt.Format(time.RFC3339))
			default:
				http.Error(w, "unexpected path: "+r.URL.Path, http.StatusNotFound)
			}
		}))
		defer srv.Close()

		exec := NewGoogleUltraExecutor(testGoogleUltraExecutorConfig())
		auth := &cliproxyauth.Auth{
			ID:         "gu-json-monthly",
			Provider:   constant.GoogleUltra,
			Attributes: map[string]string{"base_url": srv.URL},
			Metadata:   map[string]any{"access_token": "tok-json-monthly"},
		}
		_, errExec := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "gemini-4-neon",
			Payload: []byte(`{"model":"gemini-4-neon","input":[{"type":"user_input","content":[{"type":"text","text":"hi"}]}]}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatInteractions})
		var se statusErr
		if !errors.As(errExec, &se) {
			t.Fatalf("expected statusErr, got %T: %v", errExec, errExec)
		}
		if se.StatusCode() != http.StatusTooManyRequests || !se.IsCredentialScoped() || se.RetryAfter() == nil {
			t.Fatalf("JSON 200 monthly 429 statusErr = (code=%d cred=%v retry=%v), want (429, true, non-nil)", se.StatusCode(), se.IsCredentialScoped(), se.RetryAfter())
		}
		if usageCalls.Load() != 1 {
			t.Fatalf("usage calls = %d, want 1", usageCalls.Load())
		}
	})
}

func TestGoogleUltraDailyLimit429_RemainsModelScopedWithoutUsageProbe(t *testing.T) {
	var usageCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1beta/interactions:createPerUserQuota":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"You have reached today's AI Ultra limit for gemini-4-neon. It refreshes in 2 hours, 15 minutes and 30 seconds."}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1alpha:getUsagePerUserQuota":
			usageCalls.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		default:
			http.Error(w, "unexpected path: "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer srv.Close()

	exec := NewGoogleUltraExecutor(testGoogleUltraExecutorConfig())
	auth := &cliproxyauth.Auth{
		ID:         "gu-daily",
		Provider:   constant.GoogleUltra,
		Attributes: map[string]string{"base_url": srv.URL},
		Metadata:   map[string]any{"access_token": "tok-daily"},
	}
	_, errExec := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "gemini-4-neon",
		Payload: []byte(`{"model":"gemini-4-neon","input":[{"type":"user_input","content":[{"type":"text","text":"hi"}]}]}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatInteractions})

	var se statusErr
	if !errors.As(errExec, &se) {
		t.Fatalf("expected statusErr, got %T: %v", errExec, errExec)
	}
	if se.StatusCode() != http.StatusTooManyRequests {
		t.Fatalf("StatusCode() = %d, want 429", se.StatusCode())
	}
	if se.IsCredentialScoped() {
		t.Fatal("daily per-model 429 must remain model-scoped (IsCredentialScoped() == false)")
	}
	wantDelay := 2*time.Hour + 15*time.Minute + 30*time.Second
	if se.RetryAfter() == nil || *se.RetryAfter() != wantDelay {
		t.Fatalf("RetryAfter() = %v, want %v", se.RetryAfter(), wantDelay)
	}
	if usageCalls.Load() != 0 {
		t.Fatalf("daily per-model 429 unexpectedly probed usage endpoint (%d calls)", usageCalls.Load())
	}
}

func TestGoogleUltraMonthlyAllowance429_ExplicitRetryAfterPreservedWithoutUsageProbe(t *testing.T) {
	var usageCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1beta/interactions:createPerUserQuota":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "86400")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(testGoogleUltraMonthlyAllowance429Body))
		case r.Method == http.MethodGet && r.URL.Path == "/v1alpha:getUsagePerUserQuota":
			usageCalls.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"remainingPercentage":0,"resetTime":"2099-01-01T00:00:00Z"}`))
		default:
			http.Error(w, "unexpected path: "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer srv.Close()

	exec := NewGoogleUltraExecutor(testGoogleUltraExecutorConfig())
	auth := &cliproxyauth.Auth{
		ID:         "gu-explicit-retry",
		Provider:   constant.GoogleUltra,
		Attributes: map[string]string{"base_url": srv.URL},
		Metadata:   map[string]any{"access_token": "tok-explicit"},
	}
	_, errExec := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "gemini-4-neon",
		Payload: []byte(`{"model":"gemini-4-neon","input":[{"type":"user_input","content":[{"type":"text","text":"hi"}]}]}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatInteractions})

	var se statusErr
	if !errors.As(errExec, &se) {
		t.Fatalf("expected statusErr, got %T: %v", errExec, errExec)
	}
	if !se.IsCredentialScoped() {
		t.Fatal("expected IsCredentialScoped() == true")
	}
	if se.RetryAfter() == nil || *se.RetryAfter() != 24*time.Hour {
		t.Fatalf("RetryAfter() = %v, want 24h", se.RetryAfter())
	}
	if usageCalls.Load() != 0 {
		t.Fatalf("explicit Retry-After unexpectedly probed usage endpoint (%d calls)", usageCalls.Load())
	}
}

func TestGoogleUltraMonthlyAllowance429_Proto3OmittedAndPositiveRemainingAndFallback(t *testing.T) {
	fixedNow := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	resetAt := fixedNow.Add(14 * 24 * time.Hour)

	t.Run("proto3_omitted_remaining_percentage_uses_reset_time", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1beta/interactions:createPerUserQuota":
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(testGoogleUltraMonthlyAllowance429Body))
			case "/v1alpha:getUsagePerUserQuota":
				w.WriteHeader(http.StatusOK)
				_, _ = fmt.Fprintf(w, `{"resetTime":%q}`, resetAt.Format(time.RFC3339))
			default:
				http.Error(w, "unexpected", http.StatusNotFound)
			}
		}))
		defer srv.Close()

		exec := NewGoogleUltraExecutor(testGoogleUltraExecutorConfig())
		exec.nowFunc = func() time.Time { return fixedNow }
		exec.usageCache.SetNowFunc(exec.nowFunc)

		auth := &cliproxyauth.Auth{
			ID:         "gu-proto3",
			Provider:   constant.GoogleUltra,
			Attributes: map[string]string{"base_url": srv.URL},
			Metadata:   map[string]any{"access_token": "tok-proto3"},
		}
		_, errExec := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "gemini-4-neon",
			Payload: []byte(`{"model":"gemini-4-neon","input":[{"type":"user_input","content":[{"type":"text","text":"hi"}]}]}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatInteractions})

		var se statusErr
		if !errors.As(errExec, &se) || !se.IsCredentialScoped() || se.RetryAfter() == nil || *se.RetryAfter() != 14*24*time.Hour {
			t.Fatalf("statusErr = (%+v, retry=%v), want cred=true retry=14d", se, se.RetryAfter())
		}
	})

	t.Run("positive_remaining_percentage_does_not_pin_credential_or_use_stale_signal", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1beta/interactions:createPerUserQuota":
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(testGoogleUltraMonthlyAllowance429Body))
			case "/v1alpha:getUsagePerUserQuota":
				w.WriteHeader(http.StatusOK)
				_, _ = fmt.Fprintf(w, `{"remainingPercentage":100,"resetTime":%q}`, fixedNow.Add(30*24*time.Hour).Format(time.RFC3339))
			default:
				http.Error(w, "unexpected", http.StatusNotFound)
			}
		}))
		defer srv.Close()

		exec := NewGoogleUltraExecutor(testGoogleUltraExecutorConfig())
		exec.nowFunc = func() time.Time { return fixedNow }
		exec.usageCache.SetNowFunc(exec.nowFunc)

		auth := &cliproxyauth.Auth{
			ID:         "gu-reset-race",
			Provider:   constant.GoogleUltra,
			Attributes: map[string]string{"base_url": srv.URL},
			Metadata:   map[string]any{"access_token": "tok-reset-race"},
			Quota: cliproxyauth.QuotaState{
				Signals: map[string]string{
					"monthly_quota_reset_at": resetAt.Format(time.RFC3339),
				},
			},
		}
		_, errExec := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "gemini-4-neon",
			Payload: []byte(`{"model":"gemini-4-neon","input":[{"type":"user_input","content":[{"type":"text","text":"hi"}]}]}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatInteractions})

		var se statusErr
		if !errors.As(errExec, &se) || !se.IsCredentialScoped() || se.RetryAfter() != nil {
			t.Fatalf("reset-race statusErr = (cred=%v retry=%v), want (true, nil)", se.IsCredentialScoped(), se.RetryAfter())
		}
	})

	t.Run("usage_endpoint_failure_stays_credential_scoped_and_falls_back_to_signals", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1beta/interactions:createPerUserQuota":
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(testGoogleUltraMonthlyAllowance429Body))
			case "/v1alpha:getUsagePerUserQuota":
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte("internal error"))
			default:
				http.Error(w, "unexpected", http.StatusNotFound)
			}
		}))
		defer srv.Close()

		exec := NewGoogleUltraExecutor(testGoogleUltraExecutorConfig())
		exec.nowFunc = func() time.Time { return fixedNow }
		exec.usageCache.SetNowFunc(exec.nowFunc)

		authWithoutSignal := &cliproxyauth.Auth{
			ID:         "gu-fail-nosig",
			Provider:   constant.GoogleUltra,
			Attributes: map[string]string{"base_url": srv.URL},
			Metadata:   map[string]any{"access_token": "tok-fail-nosig"},
		}
		_, errNoSig := exec.Execute(context.Background(), authWithoutSignal, cliproxyexecutor.Request{
			Model:   "gemini-4-neon",
			Payload: []byte(`{"model":"gemini-4-neon","input":[{"type":"user_input","content":[{"type":"text","text":"hi"}]}]}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatInteractions})
		var seNoSig statusErr
		if !errors.As(errNoSig, &seNoSig) || !seNoSig.IsCredentialScoped() || seNoSig.RetryAfter() != nil {
			t.Fatalf("no-signal statusErr = (cred=%v retry=%v), want (true, nil)", seNoSig.IsCredentialScoped(), seNoSig.RetryAfter())
		}

		authWithSignal := &cliproxyauth.Auth{
			ID:         "gu-fail-sig",
			Provider:   constant.GoogleUltra,
			Attributes: map[string]string{"base_url": srv.URL},
			Metadata:   map[string]any{"access_token": "tok-fail-sig"},
			Quota: cliproxyauth.QuotaState{
				Signals: map[string]string{
					"monthly_quota_remaining_percent": "0%",
					"monthly_quota_reset_at":          resetAt.Format(time.RFC3339),
				},
			},
		}
		_, errWithSig := exec.Execute(context.Background(), authWithSignal, cliproxyexecutor.Request{
			Model:   "gemini-4-neon",
			Payload: []byte(`{"model":"gemini-4-neon","input":[{"type":"user_input","content":[{"type":"text","text":"hi"}]}]}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatInteractions})
		var seWithSig statusErr
		if !errors.As(errWithSig, &seWithSig) || !seWithSig.IsCredentialScoped() || seWithSig.RetryAfter() == nil || *seWithSig.RetryAfter() != 14*24*time.Hour {
			t.Fatalf("signal-fallback statusErr = (cred=%v retry=%v), want (true, 14d)", seWithSig.IsCredentialScoped(), seWithSig.RetryAfter())
		}
	})
}

func TestGoogleUltraMonthlyAllowance429_ConcurrentRequestsCoalesceUsageProbe(t *testing.T) {
	fixedNow := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	resetAt := fixedNow.Add(15 * 24 * time.Hour)

	var usageCalls atomic.Int32
	usageStarted := make(chan struct{})
	releaseUsage := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1beta/interactions:createPerUserQuota":
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(testGoogleUltraMonthlyAllowance429Body))
		case "/v1alpha:getUsagePerUserQuota":
			if usageCalls.Add(1) == 1 {
				close(usageStarted)
				<-releaseUsage
			}
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprintf(w, `{"remainingPercentage":0,"resetTime":%q}`, resetAt.Format(time.RFC3339))
		default:
			http.Error(w, "unexpected", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	exec := NewGoogleUltraExecutor(testGoogleUltraExecutorConfig())
	exec.nowFunc = func() time.Time { return fixedNow }
	exec.usageCache.SetNowFunc(exec.nowFunc)

	auth := &cliproxyauth.Auth{
		ID:         "gu-concurrent",
		Provider:   constant.GoogleUltra,
		Attributes: map[string]string{"base_url": srv.URL},
		Metadata:   map[string]any{"access_token": "tok-concurrent", "refresh_token": "rt-concurrent"},
	}

	const workers = 6
	errs := make([]error, workers)
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(idx int) {
			defer wg.Done()
			_, errs[idx] = exec.Execute(context.Background(), auth.Clone(), cliproxyexecutor.Request{
				Model:   "gemini-4-neon",
				Payload: []byte(`{"model":"gemini-4-neon","input":[{"type":"user_input","content":[{"type":"text","text":"hi"}]}]}`),
			}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatInteractions})
		}(i)
	}
	<-usageStarted
	close(releaseUsage)
	wg.Wait()

	if got := usageCalls.Load(); got != 1 {
		t.Fatalf("concurrent monthly 429s triggered %d usage probes, want 1", got)
	}
	for i, errExec := range errs {
		var se statusErr
		if !errors.As(errExec, &se) || !se.IsCredentialScoped() || se.RetryAfter() == nil || *se.RetryAfter() != 15*24*time.Hour {
			t.Fatalf("worker %d statusErr = (cred=%v retry=%v err=%v), want (true, 15d)", i, se.IsCredentialScoped(), se.RetryAfter(), errExec)
		}
	}
}

func TestResolveGoogleUltraUsageURL(t *testing.T) {
	cases := []struct {
		name string
		auth *cliproxyauth.Auth
		want string
	}{
		{
			name: "default",
			auth: nil,
			want: googleultra.DefaultAPIBaseURL + "/v1alpha:getUsagePerUserQuota",
		},
		{
			name: "custom_origin",
			auth: &cliproxyauth.Auth{Attributes: map[string]string{"base_url": "https://example.test/"}},
			want: "https://example.test/v1alpha:getUsagePerUserQuota",
		},
		{
			name: "custom_v1beta_stripped",
			auth: &cliproxyauth.Auth{Attributes: map[string]string{"base_url": "https://example.test/v1beta"}},
			want: "https://example.test/v1alpha:getUsagePerUserQuota",
		},
		{
			name: "custom_v1alpha_preserved",
			auth: &cliproxyauth.Auth{Attributes: map[string]string{"base_url": "https://example.test/v1alpha"}},
			want: "https://example.test/v1alpha:getUsagePerUserQuota",
		},
		{
			name: "subpath_v1beta_stripped",
			auth: &cliproxyauth.Auth{Metadata: map[string]any{"base_url": "https://proxy.example.test/gemini/v1beta/"}},
			want: "https://proxy.example.test/gemini/v1alpha:getUsagePerUserQuota",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveGoogleUltraUsageURL(tc.auth); got != tc.want {
				t.Fatalf("resolveGoogleUltraUsageURL = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestGoogleUltraUsageProbe_SnapshotsStaticHeadersWithoutReadingGinContext(t *testing.T) {
	fixedNow := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	resetAt := fixedNow.Add(12 * 24 * time.Hour)

	headersCh := make(chan http.Header, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1beta/interactions:createPerUserQuota":
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(testGoogleUltraMonthlyAllowance429Body))
		case "/v1alpha:getUsagePerUserQuota":
			select {
			case headersCh <- r.Header.Clone():
			default:
			}
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprintf(w, `{"remainingPercentage":0,"resetTime":%q}`, resetAt.Format(time.RFC3339))
		default:
			http.Error(w, "unexpected", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	gin.SetMode(gin.TestMode)
	ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ginCtx.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	ginCtx.Request.Header.Set("X-Client-Secret", "caller-secret-must-not-leak")
	ctx := context.WithValue(context.Background(), "gin", ginCtx)

	exec := NewGoogleUltraExecutor(testGoogleUltraExecutorConfig())
	exec.nowFunc = func() time.Time { return fixedNow }
	exec.usageCache.SetNowFunc(exec.nowFunc)

	auth := &cliproxyauth.Auth{
		ID:       "gu-gin-isolated",
		Provider: constant.GoogleUltra,
		Attributes: map[string]string{
			"base_url":              srv.URL,
			"header:X-Static-Trace": "keep-static",
			"header:X-Dynamic-Leak": "$X-Client-Secret",
			"header:X-Goog-Api-Key": "must-strip",
			"header:DPoP":           "must-strip",
		},
		Metadata: map[string]any{"access_token": "tok-gin-isolated"},
	}
	_, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
		Model:   "gemini-4-neon",
		Payload: []byte(`{"model":"gemini-4-neon","input":[{"type":"user_input","content":[{"type":"text","text":"hi"}]}]}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatInteractions})

	var se statusErr
	if !errors.As(errExec, &se) || !se.IsCredentialScoped() || se.RetryAfter() == nil {
		t.Fatalf("statusErr = (cred=%v retry=%v err=%v), want (true, non-nil)", se.IsCredentialScoped(), se.RetryAfter(), errExec)
	}
	var gotHeaders http.Header
	select {
	case gotHeaders = <-headersCh:
	default:
		t.Fatal("usage endpoint was not called")
	}
	if gotHeaders.Get("X-Static-Trace") != "keep-static" {
		t.Fatalf("X-Static-Trace = %q, want keep-static", gotHeaders.Get("X-Static-Trace"))
	}
	if gotHeaders.Get("X-Dynamic-Leak") != "" {
		t.Fatalf("dynamic Gin header leaked to usage probe: %q", gotHeaders.Get("X-Dynamic-Leak"))
	}
	if gotHeaders.Get("DPoP") != "" || gotHeaders.Get("X-Goog-Api-Key") != "" {
		t.Fatalf("forbidden header leaked to usage probe: %v", gotHeaders)
	}
}
