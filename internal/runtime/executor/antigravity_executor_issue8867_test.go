package executor

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestAntigravityIssue8867_CountTokensPreFinalizationNormalization(t *testing.T) {
	t.Run("deduplicates duplicate object keys first-wins before deletes and FinalizePayloadDoc", func(t *testing.T) {
		raw := []byte(`{"project":"proj-first","project":"proj-leaked","model":"m-first","model":"m-leaked","request":{"model":"models/custom-tokenizer","contents":[{"role":"user","parts":[{"text":"first"}]}],"safetySettings":[{"category":"HARM_CATEGORY_HATE_SPEECH","threshold":"BLOCK_NONE"}],"safetySettings":[{"category":"HARM_CATEGORY_DANGEROUS_CONTENT","threshold":"BLOCK_ONLY_HIGH"}],"labels":{"first":"1"},"labels":{"leaked":"2"},"generationConfig":{"thinkingConfig":{"thinkingLevel":"3","thinkingLevel":"low"}}},"request":{"contents":[{"role":"user","parts":[{"text":"second"}]}],"safetySettings":[{"category":"HARM_CATEGORY_HARASSMENT","threshold":"BLOCK_NONE"}],"aicode":{"experience":"leaked-exp"},"service_account":"leaked@example.iam.gserviceaccount.com"}}`)

		captured := captureAntigravityCountTokensBody(
			t,
			&config.Config{},
			"issue8867-dedup",
			cliproxyexecutor.Request{
				Model:   "gemini-custom-unmapped",
				Payload: raw,
			},
			cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatAntigravity,
				ResponseFormat:  sdktranslator.FormatAntigravity,
				OriginalRequest: raw,
			},
		)

		wire := string(captured)
		if strings.Count(wire, `"request":`) != 1 {
			t.Fatalf("expected exactly one request container in wire bytes, got: %s", wire)
		}
		for _, forbidden := range []string{"proj-first", "proj-leaked", "m-first", "m-leaked", "safetySettings", "labels", "leaked-exp", "service_account", `"low"`} {
			if strings.Contains(wire, forbidden) {
				t.Fatalf("forbidden duplicate/stripped substring %q leaked into wire bytes: %s", forbidden, wire)
			}
		}
		if gotModel := ojson.GetBytesNoCopy(captured, "request.model").String(); gotModel != "models/custom-tokenizer" {
			t.Fatalf("request.model = %q, want models/custom-tokenizer; wire=%s", gotModel, wire)
		}
		gotLevel := ojson.GetBytesNoCopy(captured, "request.generationConfig.thinkingConfig.thinkingLevel")
		if gotLevel.Type != ojson.Number || gotLevel.Raw != "3" {
			t.Fatalf("thinkingLevel = (type=%v raw=%s), want number 3; wire=%s", gotLevel.Type, gotLevel.Raw, wire)
		}
	})

	t.Run("normalizes lowercase and numeric-string thinkingLevel before FinalizePayloadDoc", func(t *testing.T) {
		cases := []struct {
			name     string
			payload  string
			wantType ojson.Type
			wantRaw  string
		}{
			{
				name:     "camelCase_lowercase_high",
				payload:  `{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"high"}}}}`,
				wantType: ojson.String,
				wantRaw:  `"HIGH"`,
			},
			{
				name:     "camelCase_numeric_string_3",
				payload:  `{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"3"}}}}`,
				wantType: ojson.Number,
				wantRaw:  "3",
			},
			{
				name:     "snake_case_numeric_string_5",
				payload:  `{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generation_config":{"thinking_config":{"thinking_level":"5"}}}}`,
				wantType: ojson.Number,
				wantRaw:  "5",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				raw := []byte(tc.payload)
				captured := captureAntigravityCountTokensBody(
					t,
					&config.Config{},
					"issue8867-think-"+tc.name,
					cliproxyexecutor.Request{
						Model:   "gemini-custom-unmapped",
						Payload: raw,
					},
					cliproxyexecutor.Options{
						SourceFormat:    sdktranslator.FormatAntigravity,
						ResponseFormat:  sdktranslator.FormatAntigravity,
						OriginalRequest: raw,
					},
				)
				got := ojson.GetBytesNoCopy(captured, "request.generationConfig.thinkingConfig.thinkingLevel")
				if !got.Exists() || got.Type != tc.wantType || got.Raw != tc.wantRaw {
					t.Fatalf("thinkingLevel = (exists=%v type=%v raw=%s), want (type=%v raw=%s); wire=%s",
						got.Exists(), got.Type, got.Raw, tc.wantType, tc.wantRaw, string(captured))
				}
			})
		}
	})

	t.Run("preserves FinalizePayloadDoc as the final semantic barrier over thinkingLevel normalization", func(t *testing.T) {
		cfg := &config.Config{
			Payload: config.PayloadConfig{
				Override: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{Name: "*"}},
					Params: map[string]any{"generationConfig.thinkingConfig.thinkingLevel": "medium"},
				}},
			},
		}
		raw := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"3"}}}}`)
		captured := captureAntigravityCountTokensBody(
			t,
			cfg,
			"issue8867-override-barrier",
			cliproxyexecutor.Request{
				Model:   "gemini-custom-unmapped",
				Payload: raw,
			},
			cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatAntigravity,
				ResponseFormat:  sdktranslator.FormatAntigravity,
				OriginalRequest: raw,
			},
		)
		got := ojson.GetBytesNoCopy(captured, "request.generationConfig.thinkingConfig.thinkingLevel")
		if got.Type != ojson.String || got.Raw != `"medium"` {
			t.Fatalf("thinkingLevel = (type=%v raw=%s), want payload override \"medium\"; wire=%s", got.Type, got.Raw, string(captured))
		}
	})

	t.Run("control preserves caller-supplied request.model", func(t *testing.T) {
		raw := []byte(`{"request":{"model":"models/custom-tokenizer","contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		captured := captureAntigravityCountTokensBody(
			t,
			&config.Config{},
			"issue8867-control-model",
			cliproxyexecutor.Request{
				Model:   "gemini-3-flash",
				Payload: raw,
			},
			cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatAntigravity,
				ResponseFormat:  sdktranslator.FormatAntigravity,
				OriginalRequest: raw,
			},
		)
		if got := ojson.GetBytesNoCopy(captured, "request.model").String(); got != "models/custom-tokenizer" {
			t.Fatalf("request.model = %q, want models/custom-tokenizer; wire=%s", got, string(captured))
		}
	})
}

func TestAntigravityIssue8867_CountTokensPolicyErrorGuards(t *testing.T) {
	reqPayload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}}`)

	newPooledAuthAndKey := func(t *testing.T, id, baseURL string) (*config.Config, *cliproxyauth.Auth, antigravityTransportKey) {
		t.Helper()
		enabledPool := true
		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{
				ConnectionPool: config.AntigravityConnectionPoolConfig{
					Enabled: &enabledPool,
				},
			},
		}
		auth := &cliproxyauth.Auth{
			ID:         id,
			Provider:   "antigravity",
			Attributes: map[string]string{"base_url": baseURL},
			Metadata: map[string]any{
				"access_token":  "token-" + id,
				"refresh_token": "refresh-" + id,
				"project_id":    "project-1",
				"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
			},
		}
		t.Cleanup(func() {
			closeAntigravityAuthIdleTransports(auth)
			resetAntigravityCreditsRetryState()
		})
		client := newAntigravityHTTPClient(context.Background(), cfg, auth, 0)
		if client.Transport == nil {
			t.Fatal("expected pooled transport to be initialized")
		}
		settings := resolveAntigravityPoolSettings(cfg)
		key := antigravityTransportKey{
			credential:          antigravityTransportScope(auth),
			base:                antigravityBaseTransport,
			shortMode:           settings.shortMode,
			idleConnTimeout:     settings.idleConnTimeout,
			maxIdleConnsPerHost: settings.maxIdleConnsPerHost,
		}
		if !antigravityTransports.Contains(key) {
			t.Fatal("expected pooled transport to be cached before CountTokens")
		}
		return cfg, auth, key
	}

	t.Run("request-only ErrorInfo does not evict idle transports or mutate credential state", func(t *testing.T) {
		cases := []struct {
			name         string
			httpStatus   int
			wantCode     int
			responseBody string
		}{
			{
				name:         "http_429_AI_POLICY_REQUIRED",
				httpStatus:   http.StatusTooManyRequests,
				wantCode:     http.StatusTooManyRequests,
				responseBody: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"policy required","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"AI_POLICY_REQUIRED"}]}}`,
			},
			{
				name:         "http_403_AI_POLICY_REQUIRED",
				httpStatus:   http.StatusForbidden,
				wantCode:     http.StatusForbidden,
				responseBody: `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"policy required","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"AI_POLICY_REQUIRED"}]}}`,
			},
			{
				name:         "http_403_UNSUPPORTED_CLIENT",
				httpStatus:   http.StatusForbidden,
				wantCode:     http.StatusForbidden,
				responseBody: `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"unsupported client","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"UNSUPPORTED_CLIENT"}]}}`,
			},
			{
				name:         "http_401_AI_POLICY_REQUIRED",
				httpStatus:   http.StatusUnauthorized,
				wantCode:     http.StatusUnauthorized,
				responseBody: `{"error":{"code":401,"status":"UNAUTHENTICATED","message":"policy required","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"AI_POLICY_REQUIRED"}]}}`,
			},
			{
				name:         "http_402_AI_POLICY_REQUIRED",
				httpStatus:   http.StatusPaymentRequired,
				wantCode:     http.StatusPaymentRequired,
				responseBody: `{"error":{"code":402,"status":"FAILED_PRECONDITION","message":"policy required","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"AI_POLICY_REQUIRED"}]}}`,
			},
			{
				name:         "in_band_200_403_AI_POLICY_REQUIRED",
				httpStatus:   http.StatusOK,
				wantCode:     http.StatusForbidden,
				responseBody: `{"error":{"code":7,"status":"PERMISSION_DENIED","message":"policy required","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"AI_POLICY_REQUIRED"}]}}`,
			},
			{
				name:         "in_band_200_429_UNSUPPORTED_CLIENT",
				httpStatus:   http.StatusOK,
				wantCode:     http.StatusTooManyRequests,
				responseBody: `{"error":{"code":8,"status":"RESOURCE_EXHAUSTED","message":"unsupported client","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"UNSUPPORTED_CLIENT"}]}}`,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				resetAntigravityCreditsRetryState()
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.httpStatus)
					_, _ = w.Write([]byte(tc.responseBody))
				}))
				defer srv.Close()

				cfg, auth, key := newPooledAuthAndKey(t, "issue8867-reqonly-"+tc.name, srv.URL)
				exec := NewAntigravityExecutor(cfg)

				_, errCount := exec.CountTokens(context.Background(), auth, cliproxyexecutor.Request{
					Model:   "gemini-3-flash",
					Payload: reqPayload,
				}, cliproxyexecutor.Options{
					SourceFormat:    sdktranslator.FormatAntigravity,
					ResponseFormat:  sdktranslator.FormatAntigravity,
					OriginalRequest: reqPayload,
				})
				var sErr statusErr
				if !errors.As(errCount, &sErr) || sErr.StatusCode() != tc.wantCode {
					t.Fatalf("CountTokens() err = %#v, want statusErr code %d", errCount, tc.wantCode)
				}
				if !sErr.IsRequestScoped() || !sErr.IsRequestStop() || sErr.IsCredentialScoped() {
					t.Fatalf("statusErr flags = (requestScoped=%v requestStop=%v credentialScoped=%v), want (true, true, false)",
						sErr.IsRequestScoped(), sErr.IsRequestStop(), sErr.IsCredentialScoped())
				}
				if !antigravityTransports.Contains(key) {
					t.Fatalf("expected pooled transport to remain cached on request-only policy error (%s)", tc.name)
				}
				if _, disabled := antigravityCreditsFailureByAuth.Load(antigravityCreditsTestCacheKey(auth)); disabled {
					t.Fatalf("unexpected permanent credits disable on request-only policy error (%s)", tc.name)
				}
				if inCooldown, _, errCooldown := antigravityIsInShortCooldownRequired(context.Background(), auth, "gemini-3-flash", time.Now()); errCooldown != nil || inCooldown {
					t.Fatalf("unexpected short cooldown (inCooldown=%v, err=%v) on request-only policy error (%s)", inCooldown, errCooldown, tc.name)
				}
			})
		}
	})

	t.Run("credential-terminal and dual-terminal errors evict idle transports consistently with applyAntigravityUpstreamError", func(t *testing.T) {
		cases := []struct {
			name                string
			httpStatus          int
			responseBody        string
			wantCreditsDisabled bool
		}{
			{
				name:                "http_429_TOS_VIOLATION_evicts_via_policyCredTerm",
				httpStatus:          http.StatusTooManyRequests,
				responseBody:        `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"tos violation","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"}]}}`,
				wantCreditsDisabled: false,
			},
			{
				name:                "http_429_BILLING_DISABLED_evicts_once",
				httpStatus:          http.StatusTooManyRequests,
				responseBody:        `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"billing disabled","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"BILLING_DISABLED"}]}}`,
				wantCreditsDisabled: false,
			},
			{
				name:                "http_400_BILLING_DISABLED_evicts_via_default_policyCredTerm",
				httpStatus:          http.StatusBadRequest,
				responseBody:        `{"error":{"code":400,"status":"FAILED_PRECONDITION","message":"billing disabled","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"BILLING_DISABLED"}]}}`,
				wantCreditsDisabled: false,
			},
			{
				name:                "http_402_VALIDATION_REQUIRED_evicts_without_disabling_credits",
				httpStatus:          http.StatusPaymentRequired,
				responseBody:        `{"error":{"code":402,"status":"FAILED_PRECONDITION","message":"validation required","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"VALIDATION_REQUIRED"}]}}`,
				wantCreditsDisabled: false,
			},
			{
				name:                "http_402_plain_evicts_and_disables_credits",
				httpStatus:          http.StatusPaymentRequired,
				responseBody:        `{"error":{"code":402,"status":"FAILED_PRECONDITION","message":"payment required"}}`,
				wantCreditsDisabled: true,
			},
			{
				name:                "http_429_plain_evicts_idle_transports",
				httpStatus:          http.StatusTooManyRequests,
				responseBody:        `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"resource exhausted"}}`,
				wantCreditsDisabled: false,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				resetAntigravityCreditsRetryState()
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.httpStatus)
					_, _ = w.Write([]byte(tc.responseBody))
				}))
				defer srv.Close()

				cfg, auth, key := newPooledAuthAndKey(t, "issue8867-credterm-"+tc.name, srv.URL)
				exec := NewAntigravityExecutor(cfg)

				_, errCount := exec.CountTokens(context.Background(), auth, cliproxyexecutor.Request{
					Model:   "gemini-3-flash",
					Payload: reqPayload,
				}, cliproxyexecutor.Options{
					SourceFormat:    sdktranslator.FormatAntigravity,
					ResponseFormat:  sdktranslator.FormatAntigravity,
					OriginalRequest: reqPayload,
				})
				var sErr statusErr
				if !errors.As(errCount, &sErr) || sErr.StatusCode() != tc.httpStatus {
					t.Fatalf("CountTokens() err = %#v, want statusErr code %d", errCount, tc.httpStatus)
				}
				if antigravityTransports.Contains(key) {
					t.Fatalf("expected pooled transport to be evicted on %s", tc.name)
				}
				_, disabled := antigravityCreditsFailureByAuth.Load(antigravityCreditsTestCacheKey(auth))
				if disabled != tc.wantCreditsDisabled {
					t.Fatalf("credits permanently disabled = %v, want %v (%s)", disabled, tc.wantCreditsDisabled, tc.name)
				}
			})
		}
	})
}
