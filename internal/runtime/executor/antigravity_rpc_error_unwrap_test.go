package executor

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestAntigravityArrayWrappedRPCErrorsParsed(t *testing.T) {
	t.Run("decideAntigravity429WithHeaders unwraps array-wrapped payloads", func(t *testing.T) {
		quotaBody := []byte(`  [{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Quota exhausted","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED"},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"600s"}]}}]`)
		decision := decideAntigravity429WithHeaders(quotaBody, nil)
		if decision.kind != antigravity429DecisionFullQuotaExhausted {
			t.Fatalf("decideAntigravity429WithHeaders(quota array).kind = %q, want %q", decision.kind, antigravity429DecisionFullQuotaExhausted)
		}
		if decision.reason != "QUOTA_EXHAUSTED" {
			t.Fatalf("decideAntigravity429WithHeaders(quota array).reason = %q, want QUOTA_EXHAUSTED", decision.reason)
		}
		if decision.retryAfter == nil || *decision.retryAfter != 600*time.Second {
			t.Fatalf("decideAntigravity429WithHeaders(quota array).retryAfter = %v, want 600s", decision.retryAfter)
		}

		rateLimitShortBody := []byte(`[{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED"},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"1s"}]}}]`)
		shortDecision := decideAntigravity429WithHeaders(rateLimitShortBody, nil)
		if shortDecision.kind != antigravity429DecisionInstantRetrySameAuth {
			t.Fatalf("decideAntigravity429WithHeaders(short rate limit array).kind = %q, want %q", shortDecision.kind, antigravity429DecisionInstantRetrySameAuth)
		}
		if shortDecision.retryAfter == nil || *shortDecision.retryAfter != time.Second {
			t.Fatalf("decideAntigravity429WithHeaders(short rate limit array).retryAfter = %v, want 1s", shortDecision.retryAfter)
		}

		rateLimitMedBody := []byte(`[{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED"},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"30s"}]}}]`)
		medDecision := decideAntigravity429WithHeaders(rateLimitMedBody, nil)
		if medDecision.kind != antigravity429DecisionShortCooldownSwitchAuth {
			t.Fatalf("decideAntigravity429WithHeaders(medium rate limit array).kind = %q, want %q", medDecision.kind, antigravity429DecisionShortCooldownSwitchAuth)
		}
	})

	t.Run("antigravityHasExplicitCreditsBalanceExhaustedReason unwraps array-wrapped payloads", func(t *testing.T) {
		body := []byte(`  [{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"INSUFFICIENT_G1_CREDITS_BALANCE"}]}}]`)
		if !antigravityHasExplicitCreditsBalanceExhaustedReason(body) {
			t.Fatal("antigravityHasExplicitCreditsBalanceExhaustedReason(array) = false, want true")
		}
	})

	t.Run("parseAntigravityTOSViolation unwraps array-wrapped 403 and gRPC 7 payloads", func(t *testing.T) {
		wrapped403 := []byte("  [" + antigravityTOSBody + "]")
		v := parseAntigravityTOSViolation(wrapped403)
		if v == nil {
			t.Fatal("parseAntigravityTOSViolation(array 403) = nil, want TOS violation match")
		}
		if v.AppealURL != "https://forms.gle/hGzM9MEUv2azZsrb9" || v.AppealURLText != "Submit Appeal" {
			t.Fatalf("parseAntigravityTOSViolation(array 403) = %+v, want appeal metadata", v)
		}

		wrappedGRPC7 := []byte(`[{"error":{"code":7,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION","metadata":{"appeal_url":"https://forms.gle/grpc7","appeal_url_link_text":"Appeal"}}]}}] `)
		v7 := parseAntigravityTOSViolation(wrappedGRPC7)
		if v7 == nil || v7.AppealURL != "https://forms.gle/grpc7" {
			t.Fatalf("parseAntigravityTOSViolation(array gRPC 7) = %+v, want match with appeal URL", v7)
		}
	})

	t.Run("Execute surfaces HTTP 200 in-band array-wrapped 429 and 403 TOS_VIOLATION errors", func(t *testing.T) {
		reqPayload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		wrapped429 := `[{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Quota exhausted","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"INSUFFICIENT_G1_CREDITS_BALANCE"},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"120s"}]}}]`

		resetAntigravityCreditsRetryState()
		t.Cleanup(resetAntigravityCreditsRetryState)

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(wrapped429))
		}))
		defer server.Close()

		cfg := newIssue7882PooledConfig("", true)
		exec := NewAntigravityExecutor(cfg)
		auth := newIssue7882Auth("array-unwrap-exec-429", server.URL)
		t.Cleanup(func() {
			closeAntigravityAuthIdleTransports(auth)
			cliproxyauth.SetAntigravityCreditsHint(auth.ID, cliproxyauth.AntigravityCreditsHint{})
		})

		_, errExec := exec.Execute(cliproxyauth.WithAntigravityCredits(context.Background()), auth, cliproxyexecutor.Request{
			Model:   "gemini-4-argon",
			Payload: reqPayload,
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatAntigravity,
		})
		var sErr statusErr
		if !errors.As(errExec, &sErr) {
			t.Fatalf("Execute() err = %#v, want statusErr", errExec)
		}
		if sErr.StatusCode() != http.StatusTooManyRequests {
			t.Fatalf("StatusCode() = %d, want %d (err = %v)", sErr.StatusCode(), http.StatusTooManyRequests, errExec)
		}
		if sErr.RetryAfter() == nil || *sErr.RetryAfter() != 120*time.Second {
			t.Fatalf("RetryAfter() = %v, want 120s", sErr.RetryAfter())
		}
		if _, loaded := antigravityCreditsFailureByAuth.Load(auth.ID); !loaded {
			t.Fatal("expected INSUFFICIENT_G1_CREDITS_BALANCE in array-wrapped HTTP 200 in-band 429 to mark credits permanently disabled")
		}
	})

	t.Run("executeClaudeNonStream surfaces HTTP 200 SSE and raw multiline array-wrapped errors", func(t *testing.T) {
		reqPayload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		cases := []struct {
			name string
			body string
		}{
			{
				name: "sse_single_line_array_403_tos",
				body: "data: [{\"error\":{\"code\":403,\"status\":\"PERMISSION_DENIED\",\"details\":[{\"@type\":\"type.googleapis.com/google.rpc.ErrorInfo\",\"reason\":\"TOS_VIOLATION\",\"metadata\":{\"appeal_url\":\"https://forms.gle/sse-tos\"}}]}}]\n\n",
			},
			{
				name: "raw_multiline_array_403_tos",
				body: "[\n{\"error\":{\"code\":403,\"status\":\"PERMISSION_DENIED\",\"details\":[{\"@type\":\"type.googleapis.com/google.rpc.ErrorInfo\",\"reason\":\"TOS_VIOLATION\",\"metadata\":{\"appeal_url\":\"https://forms.gle/raw-tos\"}}]}}\n]\n",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				resetAntigravityCreditsRetryState()
				t.Cleanup(resetAntigravityCreditsRetryState)

				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.ReadAll(r.Body)
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(tc.body))
				}))
				defer server.Close()

				cfg := newIssue7882PooledConfig("6h", false)
				exec := NewAntigravityExecutor(cfg)
				auth := newIssue7882Auth("array-unwrap-claude-"+tc.name, server.URL)
				t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

				_, errExec := exec.executeClaudeNonStream(context.Background(), auth, cliproxyexecutor.Request{
					Model:   "claude-sonnet-4-6",
					Payload: reqPayload,
				}, cliproxyexecutor.Options{
					SourceFormat:   sdktranslator.FormatAntigravity,
					ResponseFormat: sdktranslator.FormatAntigravity,
				})
				var sErr statusErr
				if !errors.As(errExec, &sErr) {
					t.Fatalf("executeClaudeNonStream() err = %#v, want statusErr", errExec)
				}
				if sErr.StatusCode() != http.StatusForbidden || !sErr.IsTerminalTOSViolation() || !sErr.IsCredentialScoped() {
					t.Fatalf("statusErr = (status=%d tos=%v credScoped=%v), want (403, true, true)", sErr.StatusCode(), sErr.IsTerminalTOSViolation(), sErr.IsCredentialScoped())
				}
				if !antigravityInTOSPause(cfg, auth) {
					t.Fatal("expected pool-wide TOS pause to be armed on array-wrapped in-band TOS_VIOLATION")
				}
			})
		}
	})

	t.Run("ExecuteStream surfaces HTTP 200 SSE array-wrapped 429 and 403 TOS_VIOLATION errors", func(t *testing.T) {
		reqPayload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		cases := []struct {
			name       string
			sseBody    string
			wantStatus int
			wantTOS    bool
		}{
			{
				name:       "array_429_quota",
				sseBody:    "data: [{\"error\":{\"code\":429,\"status\":\"RESOURCE_EXHAUSTED\",\"details\":[{\"@type\":\"type.googleapis.com/google.rpc.ErrorInfo\",\"reason\":\"QUOTA_EXHAUSTED\"},{\"@type\":\"type.googleapis.com/google.rpc.RetryInfo\",\"retryDelay\":\"90s\"}]}}]\n\n",
				wantStatus: http.StatusTooManyRequests,
			},
			{
				name:       "array_403_tos",
				sseBody:    "data: [{\"error\":{\"code\":403,\"status\":\"PERMISSION_DENIED\",\"details\":[{\"@type\":\"type.googleapis.com/google.rpc.ErrorInfo\",\"reason\":\"TOS_VIOLATION\",\"metadata\":{\"appeal_url\":\"https://forms.gle/stream-tos\"}}]}}]\n\n",
				wantStatus: http.StatusForbidden,
				wantTOS:    true,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				resetAntigravityCreditsRetryState()
				t.Cleanup(resetAntigravityCreditsRetryState)

				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.ReadAll(r.Body)
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(tc.sseBody))
				}))
				defer server.Close()

				cfg := newIssue7882PooledConfig("6h", false)
				exec := NewAntigravityExecutor(cfg)
				auth := newIssue7882Auth("array-unwrap-stream-"+tc.name, server.URL)
				t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

				streamRes, errStream := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
					Model:   "gemini-4-argon",
					Payload: reqPayload,
				}, cliproxyexecutor.Options{
					SourceFormat:   sdktranslator.FormatAntigravity,
					ResponseFormat: sdktranslator.FormatAntigravity,
					Stream:         true,
				})
				if errStream != nil {
					t.Fatalf("ExecuteStream() returned immediate error %v, want stream chunk error", errStream)
				}
				var chunkErr error
				for ch := range streamRes.Chunks {
					if ch.Err != nil {
						chunkErr = ch.Err
					}
				}
				var sErr statusErr
				if !errors.As(chunkErr, &sErr) {
					t.Fatalf("stream chunk err = %#v, want statusErr", chunkErr)
				}
				if sErr.StatusCode() != tc.wantStatus {
					t.Fatalf("StatusCode() = %d, want %d (err = %v)", sErr.StatusCode(), tc.wantStatus, chunkErr)
				}
				if sErr.IsTerminalTOSViolation() != tc.wantTOS {
					t.Fatalf("IsTerminalTOSViolation() = %v, want %v", sErr.IsTerminalTOSViolation(), tc.wantTOS)
				}
			})
		}
	})
}
