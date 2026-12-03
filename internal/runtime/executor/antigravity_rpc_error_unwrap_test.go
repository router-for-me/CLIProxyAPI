package executor

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"strings"
	"sync/atomic"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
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
		if _, loaded := antigravityCreditsFailureByAuth.Load(antigravityCreditsTestCacheKey(auth)); !loaded {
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

func TestAntigravityRawJSONInBandSSEErrorsPreserveDiagnosticHeaders(t *testing.T) {
	reqPayload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)

	cases := []struct {
		name       string
		rawBody    string
		wantStatus int
		wantPA     string
	}{
		{
			name:       "single_line_raw_json_object_429",
			rawBody:    `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Too many requests","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED"}]}}` + "\n",
			wantStatus: http.StatusTooManyRequests,
		},
		{
			name: "multiline_pretty_raw_json_object_403_ai_policy",
			rawBody: "{\n" +
				"  \"error\": {\n" +
				"    \"code\": 403,\n" +
				"    \"status\": \"PERMISSION_DENIED\",\n" +
				"    \"message\": \"AI policy acceptance required\",\n" +
				"    \"details\": [\n" +
				"      {\"@type\": \"type.googleapis.com/google.rpc.ErrorInfo\", \"reason\": \"AI_POLICY_REQUIRED\", \"metadata\": {\"pa_id\": \"pa-raw-sse-1\"}}\n" +
				"    ]\n" +
				"  }\n" +
				"}\n",
			wantStatus: http.StatusForbidden,
			wantPA:     "pa-raw-sse-1",
		},
		{
			name: "multiline_pretty_raw_json_array_429_with_leading_comment",
			rawBody: ": keep-alive comment\n" +
				"[\n" +
				"  {\n" +
				"    \"error\": {\n" +
				"      \"code\": 429,\n" +
				"      \"status\": \"RESOURCE_EXHAUSTED\",\n" +
				"      \"message\": \"Rate limit exceeded\"\n" +
				"    }\n" +
				"  }\n" +
				"]\n",
			wantStatus: http.StatusTooManyRequests,
		},
	}

	for _, mode := range []string{"ExecuteStream", "executeClaudeNonStream"} {
		for _, tc := range cases {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				hook := &safetySignalLogHook{}
				log.AddHook(hook)
				t.Cleanup(func() {
					hooks := log.StandardLogger().Hooks
					for _, level := range hook.Levels() {
						filtered := hooks[level][:0]
						for _, existing := range hooks[level] {
							if existing != hook {
								filtered = append(filtered, existing)
							}
						}
						hooks[level] = filtered
					}
				})

				const wantSherlog = "https://sherlog.corp.google.com/raw-sse-link"
				const wantTrace = "trace-raw-sse-999"

				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.ReadAll(r.Body)
					w.Header().Set("Content-Type", "text/event-stream")
					w.Header().Set("Retry-After", "45")
					w.Header().Set("X-Goog-Sherlog-Link", wantSherlog)
					w.Header().Set("X-Cloudaicompanion-Trace-Id", wantTrace)
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(tc.rawBody))
				}))
				defer server.Close()

				exec := NewAntigravityExecutor(&config.Config{})
				auth := newIssue7882Auth("raw-sse-"+mode+"-"+tc.name, server.URL)
				t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

				var gotErr error
				if mode == "ExecuteStream" {
					streamRes, errStream := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
						Model:   "gemini-4-argon",
						Payload: reqPayload,
					}, cliproxyexecutor.Options{
						SourceFormat:   sdktranslator.FormatAntigravity,
						ResponseFormat: sdktranslator.FormatAntigravity,
						Stream:         true,
					})
					if errStream != nil {
						t.Fatalf("ExecuteStream() immediate err = %v, want stream chunk err", errStream)
					}
					for ch := range streamRes.Chunks {
						if ch.Err != nil {
							gotErr = ch.Err
						}
					}
				} else {
					_, gotErr = exec.executeClaudeNonStream(context.Background(), auth, cliproxyexecutor.Request{
						Model:   "claude-sonnet-4-6",
						Payload: reqPayload,
					}, cliproxyexecutor.Options{
						SourceFormat:   sdktranslator.FormatAntigravity,
						ResponseFormat: sdktranslator.FormatAntigravity,
					})
				}

				var sErr statusErr
				if !errors.As(gotErr, &sErr) {
					t.Fatalf("%s/%s err = %#v, want statusErr", mode, tc.name, gotErr)
				}
				if sErr.StatusCode() != tc.wantStatus {
					t.Fatalf("%s/%s status = %d, want %d", mode, tc.name, sErr.StatusCode(), tc.wantStatus)
				}
				if tc.wantStatus == http.StatusTooManyRequests && sErr.RetryAfter() != nil {
					t.Fatalf("%s/%s RetryAfter = %v, want nil (HTTP 200 SSE Retry-After must not leak into mid-stream error)", mode, tc.name, sErr.RetryAfter())
				}

				hook.mu.Lock()
				entries := append([]*log.Entry(nil), hook.entries...)
				hook.mu.Unlock()
				var foundDiag bool
				for _, entry := range entries {
					if entry.Data["sherlog_link"] == wantSherlog && entry.Data["trace_id"] == wantTrace {
						if tc.wantPA == "" || entry.Data["pa_id"] == tc.wantPA {
							foundDiag = true
							break
						}
					}
				}
				if !foundDiag {
					t.Fatalf("%s/%s missing diagnostic header log (sherlog=%q trace=%q pa_id=%q)", mode, tc.name, wantSherlog, wantTrace, tc.wantPA)
				}
			})
		}
	}

	t.Run("in-band SSE TPU error with JSON RetryInfo > 240s refuses same-auth retry", func(t *testing.T) {
		for _, mode := range []string{"ExecuteStream", "executeClaudeNonStream"} {
			t.Run(mode, func(t *testing.T) {
				sleeps := installFakeTPUSleeper(t, nil)
				var attempts atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.ReadAll(r.Body)
					attempts.Add(1)
					w.Header().Set("Content-Type", "text/event-stream")
					w.Header().Set("X-Goog-Sherlog-Link", "https://sherlog.corp.google.com/inband-cap240")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(`{"error":{"code":503,"status":"UNAVAILABLE","message":"DECODE_PREEMPTED","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"300s"}]}}` + "\n"))
				}))
				defer server.Close()

				exec := NewAntigravityExecutor(&config.Config{})
				auth := newIssue7882Auth("raw-sse-cap240-"+mode, server.URL)
				t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

				if mode == "ExecuteStream" {
					streamRes, errStream := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
						Model:   "gemini-4-argon",
						Payload: reqPayload,
					}, cliproxyexecutor.Options{
						SourceFormat:   sdktranslator.FormatAntigravity,
						ResponseFormat: sdktranslator.FormatAntigravity,
						Stream:         true,
					})
					if errStream != nil {
						t.Fatalf("ExecuteStream() immediate err = %v", errStream)
					}
					var gotErr error
					for ch := range streamRes.Chunks {
						if ch.Err != nil {
							gotErr = ch.Err
						}
					}
					if gotErr == nil {
						t.Fatal("expected stream error")
					}
				} else {
					_, errExec := exec.executeClaudeNonStream(context.Background(), auth, cliproxyexecutor.Request{
						Model:   "claude-sonnet-4-6",
						Payload: reqPayload,
					}, cliproxyexecutor.Options{
						SourceFormat:   sdktranslator.FormatAntigravity,
						ResponseFormat: sdktranslator.FormatAntigravity,
					})
					if errExec == nil {
						t.Fatal("expected error")
					}
				}
				if attempts.Load() != 1 || len(*sleeps) != 0 {
					t.Fatalf("%s attempts=%d sleeps=%v, want 1 attempt and 0 sleeps when Retry-After > 240s", mode, attempts.Load(), *sleeps)
				}
			})
		}
	})

	t.Run("normal SSE data, event, comment, and blank lines continue working alongside raw JSON error support", func(t *testing.T) {
		sseStream := strings.Join([]string{
			": keepalive",
			"event: message",
			`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"hello "}]}}]}}`,
			"",
			`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"world"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":2,"totalTokenCount":3}}}`,
			"",
			"data: [DONE]",
			"",
		}, "\n")

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(sseStream))
		}))
		defer server.Close()

		exec := NewAntigravityExecutor(&config.Config{})
		auth := newIssue7882Auth("normal-sse-parity", server.URL)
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
			t.Fatalf("ExecuteStream() err = %v", errStream)
		}
		var out strings.Builder
		for ch := range streamRes.Chunks {
			if ch.Err != nil {
				t.Fatalf("unexpected chunk err = %v", ch.Err)
			}
			out.Write(ch.Payload)
		}
		if !strings.Contains(out.String(), "hello ") || !strings.Contains(out.String(), "world") {
			t.Fatalf("normal SSE output = %q, want hello and world", out.String())
		}
	})

	t.Run("Finding 9: raw JSON objects and arrays with internal blank lines and no trailing newline at EOF emit cleanly", func(t *testing.T) {
		blankCases := []struct {
			name       string
			rawBody    string
			wantStatus int
		}{
			{
				name: "raw_object_402_with_blank_lines_and_no_trailing_newline",
				rawBody: `{

  "error": {
    "code": 402,

    "status": "FAILED_PRECONDITION",
    "message": "Payment required"
  }
}`,
				wantStatus: http.StatusPaymentRequired,
			},
			{
				name: "raw_array_429_with_blank_lines_and_no_trailing_newline",
				rawBody: `[

  {

    "error": {
      "code": 429,
      "status": "RESOURCE_EXHAUSTED",

      "message": "Quota exhausted"
    }
  }

]`,
				wantStatus: http.StatusTooManyRequests,
			},
		}

		for _, mode := range []string{"ExecuteStream", "executeClaudeNonStream"} {
			for _, tc := range blankCases {
				t.Run(mode+"/"+tc.name, func(t *testing.T) {
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						_, _ = io.ReadAll(r.Body)
						w.Header().Set("Content-Type", "text/event-stream")
						w.WriteHeader(http.StatusOK)
						_, _ = w.Write([]byte(tc.rawBody))
					}))
					defer server.Close()

					exec := NewAntigravityExecutor(&config.Config{})
					auth := newIssue7882Auth("raw-blank-"+mode+"-"+tc.name, server.URL)
					t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

					var gotErr error
					if mode == "ExecuteStream" {
						streamRes, errStream := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
							Model:   "gemini-4-argon",
							Payload: reqPayload,
						}, cliproxyexecutor.Options{
							SourceFormat:   sdktranslator.FormatAntigravity,
							ResponseFormat: sdktranslator.FormatAntigravity,
							Stream:         true,
						})
						if errStream != nil {
							t.Fatalf("ExecuteStream() immediate err = %v", errStream)
						}
						for ch := range streamRes.Chunks {
							if ch.Err != nil {
								gotErr = ch.Err
							}
						}
					} else {
						_, gotErr = exec.executeClaudeNonStream(context.Background(), auth, cliproxyexecutor.Request{
							Model:   "claude-sonnet-4-6",
							Payload: reqPayload,
						}, cliproxyexecutor.Options{
							SourceFormat:   sdktranslator.FormatAntigravity,
							ResponseFormat: sdktranslator.FormatAntigravity,
						})
					}

					var sErr statusErr
					if !errors.As(gotErr, &sErr) || sErr.StatusCode() != tc.wantStatus {
						t.Fatalf("%s/%s err = %#v, want status %d", mode, tc.name, gotErr, tc.wantStatus)
					}
				})
			}
		}
	})
}

func TestAntigravityDeferredSSEJSONErrorAtEOFAndBoundary(t *testing.T) {
	reqPayload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)

	deferred402Lines := strings.Join([]string{
		`{"error"`,
		`: {"nested"`,
		`: {"code":402,"status":"FAILED_PRECONDITION","message":"Payment required"}}`,
	}, "\n")

	deferredContentLines := strings.Join([]string{
		`{"response"`,
		`: {"nested"`,
		`: {"candidates":[{"content":{"role":"model","parts":[{"text":"part1"}]}}]}}`,
	}, "\n")

	errorCases := []struct {
		name string
		body string
	}{
		{
			name: "deferred_402_at_eof",
			body: deferred402Lines,
		},
		{
			name: "deferred_402_at_eof_with_trailing_newline",
			body: deferred402Lines + "\n",
		},
		{
			name: "deferred_402_followed_by_data_done",
			body: deferred402Lines + "\ndata: [DONE]\n\n",
		},
		{
			name: "deferred_402_followed_by_data_frame",
			body: deferred402Lines + "\n" + `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"later"}]},"finishReason":"STOP"}]}}` + "\n\n",
		},
		{
			name: "deferred_content_followed_by_raw_402_frame",
			body: deferredContentLines + "\n" + `{"error":{"code":402,"status":"FAILED_PRECONDITION","message":"Payment required"}}` + "\n",
		},
		{
			name: "deferred_response_then_absorbed_trailing_raw_402_at_eof",
			body: strings.Join([]string{
				`{"response"`,
				`: {"nested"`,
				":",
				`: {"candidates":[]}}`,
				`{"error":{"code":402,"status":"FAILED_PRECONDITION","message":"Payment required"}}`,
			}, "\n"),
		},
	}

	for _, mode := range []string{"ExecuteStream", "executeClaudeNonStream"} {
		for _, tc := range errorCases {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.ReadAll(r.Body)
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(tc.body))
				}))
				defer server.Close()

				exec := NewAntigravityExecutor(&config.Config{})
				auth := newIssue7882Auth("deferred-sse-"+mode+"-"+tc.name, server.URL)
				t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

				var gotErr error
				if mode == "ExecuteStream" {
					streamRes, errStream := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
						Model:   "gemini-4-argon",
						Payload: reqPayload,
					}, cliproxyexecutor.Options{
						SourceFormat:   sdktranslator.FormatAntigravity,
						ResponseFormat: sdktranslator.FormatAntigravity,
						Stream:         true,
					})
					if errStream != nil {
						t.Fatalf("ExecuteStream() immediate err = %v", errStream)
					}
					for ch := range streamRes.Chunks {
						if ch.Err != nil {
							gotErr = ch.Err
						}
					}
				} else {
					_, gotErr = exec.executeClaudeNonStream(context.Background(), auth, cliproxyexecutor.Request{
						Model:   "claude-sonnet-4-6",
						Payload: reqPayload,
					}, cliproxyexecutor.Options{
						SourceFormat:   sdktranslator.FormatAntigravity,
						ResponseFormat: sdktranslator.FormatAntigravity,
					})
				}

				var sErr statusErr
				if !errors.As(gotErr, &sErr) {
					t.Fatalf("%s/%s err = %#v, want statusErr", mode, tc.name, gotErr)
				}
				if sErr.StatusCode() != http.StatusPaymentRequired {
					t.Fatalf("%s/%s status = %d, want %d (err=%v)", mode, tc.name, sErr.StatusCode(), http.StatusPaymentRequired, gotErr)
				}
				if !sErr.IsCredentialScoped() {
					t.Fatalf("%s/%s IsCredentialScoped() = false, want true", mode, tc.name)
				}
			})
		}

		t.Run(mode+"/deferred_content_followed_by_data_frame_preserves_both_in_order", func(t *testing.T) {
			body := deferredContentLines + "\n" +
				`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"part2"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":2,"totalTokenCount":3}}}` + "\n\n" +
				"data: [DONE]\n\n"

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.ReadAll(r.Body)
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(body))
			}))
			defer server.Close()

			exec := NewAntigravityExecutor(&config.Config{})
			auth := newIssue7882Auth("deferred-both-"+mode, server.URL)
			t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

			var output string
			if mode == "ExecuteStream" {
				streamRes, errStream := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
					Model:   "gemini-4-argon",
					Payload: reqPayload,
				}, cliproxyexecutor.Options{
					SourceFormat:   sdktranslator.FormatAntigravity,
					ResponseFormat: sdktranslator.FormatAntigravity,
					Stream:         true,
				})
				if errStream != nil {
					t.Fatalf("ExecuteStream() immediate err = %v", errStream)
				}
				var sb strings.Builder
				for ch := range streamRes.Chunks {
					if ch.Err != nil {
						t.Fatalf("ExecuteStream() unexpected chunk err = %v", ch.Err)
					}
					sb.Write(ch.Payload)
				}
				output = sb.String()
			} else {
				resp, errExec := exec.executeClaudeNonStream(context.Background(), auth, cliproxyexecutor.Request{
					Model:   "claude-sonnet-4-6",
					Payload: reqPayload,
				}, cliproxyexecutor.Options{
					SourceFormat:   sdktranslator.FormatAntigravity,
					ResponseFormat: sdktranslator.FormatAntigravity,
				})
				if errExec != nil {
					t.Fatalf("executeClaudeNonStream() unexpected err = %v", errExec)
				}
				output = string(resp.Payload)
			}

			idx1 := strings.Index(output, "part1")
			idx2 := strings.Index(output, "part2")
			if idx1 < 0 || idx2 < 0 || idx1 >= idx2 {
				t.Fatalf("%s output = %q, want both part1 and part2 in order", mode, output)
			}
		})
	}
}
