package executor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestIssue8848DirectLoadCodeAssistCreditsProbeTokenRefresh(t *testing.T) {
	t.Run("maybeRefreshAntigravityCreditsHint refreshes expired token on direct v1internal loadCodeAssist", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		resetAntigravityCreditsRetryState()
		t.Cleanup(func() {
			resetAntigravityAICodeCaches()
			resetAntigravityCreditsRetryState()
		})
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")

		fixedNow := time.Date(2026, 12, 5, 16, 0, 0, 0, time.UTC)
		origNow := antigravityNow
		antigravityNow = func() time.Time { return fixedNow }
		t.Cleanup(func() { antigravityNow = origNow })

		var (
			oauthCalls         atomic.Int32
			oauthHadDeadline   atomic.Bool
			loadCalls          atomic.Int32
			seenLoadAuthHeader atomic.Value
		)

		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.Body != nil {
				_, _ = io.ReadAll(req.Body)
			}
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				oauthCalls.Add(1)
				if deadline, ok := req.Context().Deadline(); ok {
					remaining := time.Until(deadline)
					if remaining > 0 && remaining <= antigravityCredentialAcquisitionTimeout {
						oauthHadDeadline.Store(true)
					}
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"fresh-tok-8848","expires_in":3600}`)),
					Request:    req,
				}, nil
			case "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
				loadCalls.Add(1)
				authHdr := req.Header.Get("Authorization")
				seenLoadAuthHeader.Store(authHdr)
				if authHdr != "Bearer fresh-tok-8848" {
					return &http.Response{
						StatusCode: http.StatusUnauthorized,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"error":{"code":401,"message":"expired token"}}`)),
						Request:    req,
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"paidTier":{"id":"g1-pro-tier","availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":"1200","minimumCreditAmountForUsage":"20"}]}}`)),
					Request:    req,
				}, nil
			default:
				t.Errorf("unexpected request URL: %s", req.URL.String())
				return nil, fmt.Errorf("unexpected request URL: %s", req.URL.String())
			}
		})

		cfg := &config.Config{
			QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
			Antigravity: config.AntigravityConfig{
				AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Internal,
				RefreshMode:        "lazy",
			},
		}
		exec := NewAntigravityExecutor(cfg)
		auth := &cliproxyauth.Auth{
			ID:                "issue8848-direct-expired",
			Provider:          "antigravity",
			RegistrationEpoch: 1,
			Metadata: map[string]any{
				"access_token":  "stale-expired-tok-8848",
				"refresh_token": "rt-issue8848-expired",
				"project_id":    "proj-issue8848",
				"expired":       fixedNow.Add(-10 * time.Minute).Format(time.RFC3339),
			},
		}
		t.Cleanup(func() { cliproxyauth.SetAntigravityCreditsHintForAuth(auth, cliproxyauth.AntigravityCreditsHint{}) })

		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		exec.maybeRefreshAntigravityCreditsHint(ctx, auth, "")

		rawState, okState := antigravityCreditsHintRefreshByID.Load(antigravityCreditsRefreshKey(auth))
		if !okState {
			t.Fatal("expected queued credits refresh state to be registered")
		}
		state := rawState.(*antigravityCreditsHintRefreshState)
		waitForAntigravityCreditsRefresh(t, state)

		if got := oauthCalls.Load(); got != 1 {
			t.Fatalf("OAuth token refresh calls = %d, want 1", got)
		}
		if !oauthHadDeadline.Load() {
			t.Fatal("expected direct loadCodeAssist token acquisition to carry a bounded timeout <= antigravityCredentialAcquisitionTimeout")
		}
		if got := loadCalls.Load(); got != 1 {
			t.Fatalf("loadCodeAssist calls = %d, want 1", got)
		}
		if gotHdr, _ := seenLoadAuthHeader.Load().(string); gotHdr != "Bearer fresh-tok-8848" {
			t.Fatalf("loadCodeAssist Authorization = %q, want %q", gotHdr, "Bearer fresh-tok-8848")
		}
		hint, okHint := cliproxyauth.GetAntigravityCreditsHintForAuth(auth)
		if !okHint || !hint.Known || !hint.Available || hint.CreditAmount != 1200 || hint.MinCreditAmount != 20 {
			t.Fatalf("credits hint = (%+v, %v), want Known=true Available=true CreditAmount=1200 MinCreditAmount=20", hint, okHint)
		}
	})

	t.Run("honors default safety window and custom refresh-lead on direct v1internal loadCodeAssist", func(t *testing.T) {
		tests := []struct {
			name            string
			refreshLead     string
			expiresIn       time.Duration
			wantOAuthCalls  int32
			wantBearerToken string
		}{
			{
				name:            "default safety window refreshes expiring token",
				refreshLead:     "",
				expiresIn:       2 * time.Minute,
				wantOAuthCalls:  1,
				wantBearerToken: "refreshed-lead-tok",
			},
			{
				name:            "custom longer refresh-lead refreshes token within configured lead",
				refreshLead:     "10m",
				expiresIn:       8 * time.Minute,
				wantOAuthCalls:  1,
				wantBearerToken: "refreshed-lead-tok",
			},
			{
				name:            "custom shorter refresh-lead skips refresh outside configured lead",
				refreshLead:     "250s",
				expiresIn:       270 * time.Second,
				wantOAuthCalls:  0,
				wantBearerToken: "existing-lead-tok",
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				resetAntigravityAICodeCaches()
				resetAntigravityCreditsRetryState()
				t.Cleanup(func() {
					resetAntigravityAICodeCaches()
					resetAntigravityCreditsRetryState()
				})
				t.Setenv("USE_AICODE", "")
				t.Setenv("AICODE_ENDPOINT_URL", "")

				fixedNow := time.Date(2026, 12, 5, 16, 30, 0, 0, time.UTC)
				origNow := antigravityNow
				antigravityNow = func() time.Time { return fixedNow }
				t.Cleanup(func() { antigravityNow = origNow })

				var (
					oauthCalls atomic.Int32
					loadCalls  atomic.Int32
					gotHeader  atomic.Value
				)
				rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					if req.Body != nil {
						_, _ = io.ReadAll(req.Body)
					}
					switch req.URL.String() {
					case "https://oauth2.googleapis.com/token":
						oauthCalls.Add(1)
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": {"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"access_token":"refreshed-lead-tok","expires_in":3600}`)),
							Request:    req,
						}, nil
					case "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
						loadCalls.Add(1)
						gotHeader.Store(req.Header.Get("Authorization"))
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": {"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"paidTier":{"id":"g1-pro-tier","availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":"600","minimumCreditAmountForUsage":"10"}]}}`)),
							Request:    req,
						}, nil
					default:
						return nil, fmt.Errorf("unexpected request URL: %s", req.URL.String())
					}
				})

				cfg := &config.Config{
					QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
					Antigravity: config.AntigravityConfig{
						AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Internal,
						RefreshLead:        tc.refreshLead,
					},
				}
				exec := NewAntigravityExecutor(cfg)
				auth := &cliproxyauth.Auth{
					ID:                "issue8848-lead-" + strings.ReplaceAll(tc.name, " ", "-"),
					Provider:          "antigravity",
					RegistrationEpoch: 1,
					Metadata: map[string]any{
						"access_token":  "existing-lead-tok",
						"refresh_token": "rt-issue8848-lead-" + tc.name,
						"project_id":    "proj-issue8848-lead",
						"expired":       fixedNow.Add(tc.expiresIn).Format(time.RFC3339),
					},
				}
				t.Cleanup(func() { cliproxyauth.SetAntigravityCreditsHintForAuth(auth, cliproxyauth.AntigravityCreditsHint{}) })

				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
				exec.updateAntigravityCreditsBalance(ctx, auth, "existing-lead-tok")

				if got := oauthCalls.Load(); got != tc.wantOAuthCalls {
					t.Fatalf("OAuth calls = %d, want %d", got, tc.wantOAuthCalls)
				}
				if got := loadCalls.Load(); got != 1 {
					t.Fatalf("loadCodeAssist calls = %d, want 1", got)
				}
				if gotHdr, _ := gotHeader.Load().(string); gotHdr != "Bearer "+tc.wantBearerToken {
					t.Fatalf("loadCodeAssist Authorization = %q, want %q", gotHdr, "Bearer "+tc.wantBearerToken)
				}
			})
		}
	})

	t.Run("aborts direct loadCodeAssist when expired token refresh fails", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		resetAntigravityCreditsRetryState()
		t.Cleanup(func() {
			resetAntigravityAICodeCaches()
			resetAntigravityCreditsRetryState()
		})
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")

		fixedNow := time.Date(2026, 12, 5, 17, 0, 0, 0, time.UTC)
		origNow := antigravityNow
		antigravityNow = func() time.Time { return fixedNow }
		t.Cleanup(func() { antigravityNow = origNow })

		var oauthCalls, loadCalls atomic.Int32
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.Body != nil {
				_, _ = io.ReadAll(req.Body)
			}
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				oauthCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusInternalServerError,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":"server_error"}`)),
					Request:    req,
				}, nil
			case "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
				loadCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":401}}`)),
					Request:    req,
				}, nil
			default:
				return nil, fmt.Errorf("unexpected request URL: %s", req.URL.String())
			}
		})

		cfg := &config.Config{
			QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
			Antigravity:   config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Internal},
		}
		exec := NewAntigravityExecutor(cfg)
		auth := &cliproxyauth.Auth{
			ID:                "issue8848-expired-refresh-fail",
			Provider:          "antigravity",
			RegistrationEpoch: 1,
			Metadata: map[string]any{
				"access_token":  "expired-tok-8848",
				"refresh_token": "rt-issue8848-fail",
				"project_id":    "proj-issue8848-fail",
				"expired":       fixedNow.Add(-5 * time.Minute).Format(time.RFC3339),
			},
		}
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		exec.updateAntigravityCreditsBalance(ctx, auth, "expired-tok-8848")

		if got := oauthCalls.Load(); got != 1 {
			t.Fatalf("OAuth calls = %d, want 1", got)
		}
		if got := loadCalls.Load(); got != 0 {
			t.Fatalf("loadCodeAssist calls = %d, want 0 when token is expired and refresh failed", got)
		}
	})

	t.Run("falls back to still-valid expiring token if direct refresh fails", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		resetAntigravityCreditsRetryState()
		t.Cleanup(func() {
			resetAntigravityAICodeCaches()
			resetAntigravityCreditsRetryState()
		})
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")

		fixedNow := time.Date(2026, 12, 5, 17, 15, 0, 0, time.UTC)
		origNow := antigravityNow
		antigravityNow = func() time.Time { return fixedNow }
		t.Cleanup(func() { antigravityNow = origNow })

		var (
			oauthCalls atomic.Int32
			loadCalls  atomic.Int32
			gotHeader  atomic.Value
		)
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.Body != nil {
				_, _ = io.ReadAll(req.Body)
			}
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				oauthCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusInternalServerError,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":"server_error"}`)),
					Request:    req,
				}, nil
			case "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
				loadCalls.Add(1)
				gotHeader.Store(req.Header.Get("Authorization"))
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"paidTier":{"id":"g1-pro-tier","availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":"350","minimumCreditAmountForUsage":"10"}]}}`)),
					Request:    req,
				}, nil
			default:
				return nil, fmt.Errorf("unexpected request URL: %s", req.URL.String())
			}
		})

		cfg := &config.Config{
			QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
			Antigravity:   config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Internal},
		}
		exec := NewAntigravityExecutor(cfg)
		auth := &cliproxyauth.Auth{
			ID:                "issue8848-expiring-refresh-fail",
			Provider:          "antigravity",
			RegistrationEpoch: 1,
			Metadata: map[string]any{
				"access_token":  "expiring-valid-tok-8848",
				"refresh_token": "rt-issue8848-expiring-fail",
				"project_id":    "proj-issue8848-expiring",
				"expired":       fixedNow.Add(2 * time.Minute).Format(time.RFC3339),
			},
		}
		t.Cleanup(func() { cliproxyauth.SetAntigravityCreditsHintForAuth(auth, cliproxyauth.AntigravityCreditsHint{}) })

		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		exec.updateAntigravityCreditsBalance(ctx, auth, "expiring-valid-tok-8848")

		if got := oauthCalls.Load(); got != 1 {
			t.Fatalf("OAuth calls = %d, want 1", got)
		}
		if got := loadCalls.Load(); got != 1 {
			t.Fatalf("loadCodeAssist calls = %d, want 1", got)
		}
		if gotHdr, _ := gotHeader.Load().(string); gotHdr != "Bearer expiring-valid-tok-8848" {
			t.Fatalf("loadCodeAssist Authorization = %q, want %q", gotHdr, "Bearer expiring-valid-tok-8848")
		}
		hint, okHint := cliproxyauth.GetAntigravityCreditsHintForAuth(auth)
		if !okHint || !hint.Known || !hint.Available || hint.CreditAmount != 350 {
			t.Fatalf("credits hint = (%+v, %v), want Available=true CreditAmount=350", hint, okHint)
		}
	})

	t.Run("refreshes empty token on direct updateAntigravityCreditsBalance", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		resetAntigravityCreditsRetryState()
		t.Cleanup(func() {
			resetAntigravityAICodeCaches()
			resetAntigravityCreditsRetryState()
		})
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")

		var (
			oauthCalls atomic.Int32
			loadCalls  atomic.Int32
			gotHeader  atomic.Value
		)
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.Body != nil {
				_, _ = io.ReadAll(req.Body)
			}
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				oauthCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"fresh-from-empty-8848","expires_in":3600}`)),
					Request:    req,
				}, nil
			case "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
				loadCalls.Add(1)
				gotHeader.Store(req.Header.Get("Authorization"))
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"paidTier":{"id":"g1-pro-tier","availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":"750","minimumCreditAmountForUsage":"10"}]}}`)),
					Request:    req,
				}, nil
			default:
				return nil, fmt.Errorf("unexpected request URL: %s", req.URL.String())
			}
		})

		cfg := &config.Config{
			QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
			Antigravity:   config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Internal},
		}
		exec := NewAntigravityExecutor(cfg)
		auth := &cliproxyauth.Auth{
			ID:                "issue8848-empty-token",
			Provider:          "antigravity",
			RegistrationEpoch: 1,
			Metadata: map[string]any{
				"refresh_token": "rt-issue8848-empty",
				"project_id":    "proj-issue8848-empty",
			},
		}
		t.Cleanup(func() { cliproxyauth.SetAntigravityCreditsHintForAuth(auth, cliproxyauth.AntigravityCreditsHint{}) })

		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		exec.updateAntigravityCreditsBalance(ctx, auth, "")

		if got := oauthCalls.Load(); got != 1 {
			t.Fatalf("OAuth calls = %d, want 1", got)
		}
		if got := loadCalls.Load(); got != 1 {
			t.Fatalf("loadCodeAssist calls = %d, want 1", got)
		}
		if gotHdr, _ := gotHeader.Load().(string); gotHdr != "Bearer fresh-from-empty-8848" {
			t.Fatalf("loadCodeAssist Authorization = %q, want %q", gotHdr, "Bearer fresh-from-empty-8848")
		}
	})

	t.Run("PrepareRequestAuth background credits probe refreshes expired token with detached manager refresh coordinator", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		resetAntigravityCreditsRetryState()
		t.Cleanup(func() {
			resetAntigravityAICodeCaches()
			resetAntigravityCreditsRetryState()
		})
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")

		baseNow := time.Date(2026, 12, 5, 18, 0, 0, 0, time.UTC)
		var clockMu sync.Mutex
		currentNow := baseNow
		origNow := antigravityNow
		antigravityNow = func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return currentNow
		}
		t.Cleanup(func() { antigravityNow = origNow })

		var (
			oauthCalls        atomic.Int32
			projectLoadCalls  atomic.Int32
			creditsLoadCalls  atomic.Int32
			creditsAuthHeader atomic.Value
		)
		transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.Body != nil {
				_, _ = io.ReadAll(req.Body)
			}
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				oauthCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"bg-refreshed-tok-8848","refresh_token":"rt-rotated-8848","expires_in":3600}`)),
					Request:    req,
				}, nil
			case "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist", "https://cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
				if projectLoadCalls.CompareAndSwap(0, 1) {
					// Simulate the token expiring while project discovery is in flight.
					clockMu.Lock()
					currentNow = baseNow.Add(15 * time.Minute)
					clockMu.Unlock()
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"cloudaicompanionProject":"proj-prep-8848","paidTier":{"id":"g1-pro-tier"}}`)),
						Request:    req,
					}, nil
				}
				creditsLoadCalls.Add(1)
				authHdr := req.Header.Get("Authorization")
				creditsAuthHeader.Store(authHdr)
				if authHdr != "Bearer bg-refreshed-tok-8848" {
					return &http.Response{
						StatusCode: http.StatusUnauthorized,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"error":{"code":401,"message":"expired"}}`)),
						Request:    req,
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"paidTier":{"id":"g1-pro-tier","availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":"900","minimumCreditAmountForUsage":"10"}]}}`)),
					Request:    req,
				}, nil
			default:
				return nil, fmt.Errorf("unexpected request URL: %s", req.URL.String())
			}
		})

		store := newIssue7749MemoryStore()
		manager := cliproxyauth.NewManager(store, nil, nil)
		manager.SetRoundTripperProvider(issue7749StaticRTProvider{rt: transport})
		cfg := &config.Config{
			QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
			Antigravity:   config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Internal},
		}
		exec := NewAntigravityExecutor(cfg)
		manager.RegisterExecutor(exec)

		authID := "issue8848-prepare-bg-refresh"
		auth := &cliproxyauth.Auth{
			ID:       authID,
			FileName: authID + ".json",
			Provider: "antigravity",
			Status:   cliproxyauth.StatusActive,
			Metadata: map[string]any{
				"type":          "antigravity",
				"email":         "ag-issue8848@example.com",
				"access_token":  "initial-prep-tok-8848",
				"refresh_token": "rt-initial-8848",
				"expired":       baseNow.Add(antigravityRequestTokenSafetyWindow + time.Minute).Format(time.RFC3339),
			},
		}
		registered, errReg := manager.Register(context.Background(), auth)
		if errReg != nil {
			t.Fatalf("Register auth: %v", errReg)
		}
		t.Cleanup(func() {
			cliproxyauth.SetAntigravityCreditsHintForAuth(registered, cliproxyauth.AntigravityCreditsHint{})
		})

		prepCtx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
		prepared, errPrepare := manager.PrepareRequestAuth(prepCtx, exec, registered.Clone())
		if errPrepare != nil {
			t.Fatalf("PrepareRequestAuth() error = %v", errPrepare)
		}
		if prepared == nil || metaStringValue(prepared.Metadata, "project_id") != "proj-prep-8848" {
			t.Fatalf("PrepareRequestAuth() = %#v, want project_id=proj-prep-8848", prepared)
		}

		rawState, okState := antigravityCreditsHintRefreshByID.Load(antigravityCreditsRefreshKey(registered))
		if !okState {
			t.Fatal("expected queued background credits refresh state after PrepareRequestAuth")
		}
		waitForAntigravityCreditsRefresh(t, rawState.(*antigravityCreditsHintRefreshState))

		if got := projectLoadCalls.Load(); got != 1 {
			t.Fatalf("project discovery loadCodeAssist calls = %d, want 1", got)
		}
		if got := oauthCalls.Load(); got != 1 {
			t.Fatalf("background OAuth refresh calls = %d, want 1", got)
		}
		if got := creditsLoadCalls.Load(); got != 1 {
			t.Fatalf("background credits loadCodeAssist calls = %d, want 1", got)
		}
		if gotHdr, _ := creditsAuthHeader.Load().(string); gotHdr != "Bearer bg-refreshed-tok-8848" {
			t.Fatalf("background credits Authorization = %q, want %q", gotHdr, "Bearer bg-refreshed-tok-8848")
		}

		stored := store.get(authID)
		if stored == nil || metaStringValue(stored.Metadata, "refresh_token") != "rt-rotated-8848" {
			t.Fatalf("store did not persist rotated refresh_token from background credits refresh: %#v", stored)
		}
		if metaStringValue(stored.Metadata, "access_token") != "bg-refreshed-tok-8848" {
			t.Fatalf("store access_token = %q, want bg-refreshed-tok-8848", metaStringValue(stored.Metadata, "access_token"))
		}
		hint, okHint := cliproxyauth.GetAntigravityCreditsHintForAuth(registered)
		if !okHint || !hint.Known || !hint.Available || hint.CreditAmount != 900 {
			t.Fatalf("credits hint = (%+v, %v), want Available=true CreditAmount=900", hint, okHint)
		}
	})

	t.Run("proactive Manager refresh persists second rotated refresh_token from background credits probe", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		resetAntigravityCreditsRetryState()
		t.Cleanup(func() {
			resetAntigravityAICodeCaches()
			resetAntigravityCreditsRetryState()
		})
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")

		fixedNow := time.Now().UTC().Truncate(time.Second)
		origNow := antigravityNow
		antigravityNow = func() time.Time { return fixedNow }
		t.Cleanup(func() { antigravityNow = origNow })

		var (
			oauthMu           sync.Mutex
			seenRefreshTokens []string
			oauthCalls        atomic.Int32
			loadCalls         atomic.Int32
			creditsAuthHeader atomic.Value
		)
		transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			var bodyBytes []byte
			if req.Body != nil {
				bodyBytes, _ = io.ReadAll(req.Body)
			}
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				form, _ := url.ParseQuery(string(bodyBytes))
				callNum := oauthCalls.Add(1)
				oauthMu.Lock()
				seenRefreshTokens = append(seenRefreshTokens, form.Get("refresh_token"))
				oauthMu.Unlock()
				if callNum == 1 {
					// Short expires_in (< refresh-lead=10m) forces the background credits probe
					// queued by refreshTokenWithOptions to trigger a second OAuth refresh.
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"access_token":"tok-proactive-1","refresh_token":"rt-proactive-1","expires_in":120}`)),
						Request:    req,
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"tok-proactive-2","refresh_token":"rt-proactive-2","expires_in":3600}`)),
					Request:    req,
				}, nil
			case "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
				loadCalls.Add(1)
				creditsAuthHeader.Store(req.Header.Get("Authorization"))
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"paidTier":{"id":"g1-pro-tier","availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":"1500","minimumCreditAmountForUsage":"10"}]}}`)),
					Request:    req,
				}, nil
			default:
				return nil, fmt.Errorf("unexpected request URL: %s", req.URL.String())
			}
		})

		store := newIssue7749MemoryStore()
		manager := cliproxyauth.NewManager(store, nil, nil)
		manager.SetRoundTripperProvider(issue7749StaticRTProvider{rt: transport})
		cfg := &config.Config{
			QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
			Antigravity: config.AntigravityConfig{
				AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Internal,
				RefreshLead:        "10m",
			},
		}
		exec := NewAntigravityExecutor(cfg)
		manager.RegisterExecutor(exec)

		authID := "issue8848-proactive-two-rotations"
		registered, errReg := manager.Register(context.Background(), &cliproxyauth.Auth{
			ID:       authID,
			FileName: authID + ".json",
			Provider: "antigravity",
			Status:   cliproxyauth.StatusActive,
			Metadata: map[string]any{
				"type":          "antigravity",
				"email":         "ag-proactive-8848@example.com",
				"project_id":    "proj-proactive-8848",
				"access_token":  "tok-proactive-0",
				"refresh_token": "rt-proactive-0",
				"expired":       fixedNow.Add(-10 * time.Minute).Format(time.RFC3339),
			},
		})
		if errReg != nil {
			t.Fatalf("Register auth: %v", errReg)
		}
		t.Cleanup(func() {
			cliproxyauth.SetAntigravityCreditsHintForAuth(registered, cliproxyauth.AntigravityCreditsHint{})
		})

		refreshCtx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
		if _, errForce := manager.ForceRefreshAuth(refreshCtx, authID); errForce != nil {
			t.Fatalf("ForceRefreshAuth() error = %v", errForce)
		}

		rawState, okState := antigravityCreditsHintRefreshByID.Load(antigravityCreditsRefreshKey(registered))
		if !okState {
			t.Fatal("expected queued background credits refresh state after ForceRefreshAuth")
		}
		waitForAntigravityCreditsRefresh(t, rawState.(*antigravityCreditsHintRefreshState))

		if got := oauthCalls.Load(); got != 2 {
			t.Fatalf("OAuth refresh calls = %d, want 2", got)
		}
		oauthMu.Lock()
		gotRTs := append([]string(nil), seenRefreshTokens...)
		oauthMu.Unlock()
		if len(gotRTs) != 2 || gotRTs[0] != "rt-proactive-0" || gotRTs[1] != "rt-proactive-1" {
			t.Fatalf("OAuth refresh_token sequence = %v, want [rt-proactive-0 rt-proactive-1]", gotRTs)
		}
		if got := loadCalls.Load(); got != 1 {
			t.Fatalf("loadCodeAssist calls = %d, want 1", got)
		}
		if gotHdr, _ := creditsAuthHeader.Load().(string); gotHdr != "Bearer tok-proactive-2" {
			t.Fatalf("loadCodeAssist Authorization = %q, want %q", gotHdr, "Bearer tok-proactive-2")
		}

		stored := store.get(authID)
		if stored == nil || metaStringValue(stored.Metadata, "refresh_token") != "rt-proactive-2" {
			t.Fatalf("store refresh_token = %q, want rt-proactive-2 (stored=%#v)", metaStringValue(stored.Metadata, "refresh_token"), stored)
		}
		if metaStringValue(stored.Metadata, "access_token") != "tok-proactive-2" {
			t.Fatalf("store access_token = %q, want tok-proactive-2", metaStringValue(stored.Metadata, "access_token"))
		}
		latestMgr, okMgr := manager.GetByID(authID)
		if !okMgr || latestMgr == nil || metaStringValue(latestMgr.Metadata, "refresh_token") != "rt-proactive-2" {
			t.Fatalf("manager refresh_token = %q, want rt-proactive-2", metaStringValue(latestMgr.Metadata, "refresh_token"))
		}
		hint, okHint := cliproxyauth.GetAntigravityCreditsHintForAuth(registered)
		if !okHint || !hint.Known || !hint.Available || hint.CreditAmount != 1500 {
			t.Fatalf("credits hint = (%+v, %v), want Available=true CreditAmount=1500", hint, okHint)
		}
	})

	t.Run("failed background credits OAuth refresh does not mark parent UpstreamAttempted", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		resetAntigravityCreditsRetryState()
		t.Cleanup(func() {
			resetAntigravityAICodeCaches()
			resetAntigravityCreditsRetryState()
		})
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")

		fixedNow := time.Date(2026, 12, 5, 19, 0, 0, 0, time.UTC)
		origNow := antigravityNow
		antigravityNow = func() time.Time { return fixedNow }
		t.Cleanup(func() { antigravityNow = origNow })

		var oauthCalls, loadCalls atomic.Int32
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.Body != nil {
				_, _ = io.ReadAll(req.Body)
			}
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				oauthCalls.Add(1)
				return nil, errors.New("simulated background oauth transport error")
			case "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
				loadCalls.Add(1)
				return nil, errors.New("loadCodeAssist should not run after expired token refresh failure")
			default:
				return nil, fmt.Errorf("unexpected request URL: %s", req.URL.String())
			}
		})

		cfg := &config.Config{
			QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
			Antigravity:   config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Internal},
		}
		exec := NewAntigravityExecutor(cfg)
		auth := &cliproxyauth.Auth{
			ID:                "issue8848-tracker-isolation",
			Provider:          "antigravity",
			RegistrationEpoch: 1,
			Metadata: map[string]any{
				"access_token":  "expired-tracker-tok",
				"refresh_token": "rt-issue8848-tracker",
				"project_id":    "proj-issue8848-tracker",
				"expired":       fixedNow.Add(-5 * time.Minute).Format(time.RFC3339),
			},
		}

		parentCtx := cliproxyexecutor.WithUpstreamAttemptTracker(
			context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt)),
		)
		if cliproxyexecutor.UpstreamAttempted(parentCtx) {
			t.Fatal("parentCtx UpstreamAttempted should start false")
		}

		// 1. Queued background probe via maybeRefreshAntigravityCreditsHint.
		exec.maybeRefreshAntigravityCreditsHint(parentCtx, auth, "")
		rawState, okState := antigravityCreditsHintRefreshByID.Load(antigravityCreditsRefreshKey(auth))
		if !okState {
			t.Fatal("expected queued credits refresh state to be registered")
		}
		waitForAntigravityCreditsRefresh(t, rawState.(*antigravityCreditsHintRefreshState))
		if got := oauthCalls.Load(); got != 1 {
			t.Fatalf("queued OAuth calls = %d, want 1", got)
		}
		if cliproxyexecutor.UpstreamAttempted(parentCtx) {
			t.Fatal("queued background credits OAuth failure tainted parentCtx UpstreamAttempted")
		}

		// 2. Direct updateAntigravityCreditsBalance call with parentCtx.
		exec.updateAntigravityCreditsBalance(parentCtx, auth, "expired-tracker-tok")
		if got := oauthCalls.Load(); got != 2 {
			t.Fatalf("total OAuth calls = %d, want 2", got)
		}
		if got := loadCalls.Load(); got != 0 {
			t.Fatalf("loadCodeAssist calls = %d, want 0", got)
		}
		if cliproxyexecutor.UpstreamAttempted(parentCtx) {
			t.Fatal("direct credits OAuth failure tainted parentCtx UpstreamAttempted")
		}
	})
}
