package executor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const (
	antigravityGenericNotFoundBody      = `{"error":{"code":404,"message":"Requested entity was not found.","status":"NOT_FOUND"}}`
	antigravityInBandGRPC5Body          = `{"error":{"code":5,"message":"Requested entity was not found","status":"NOT_FOUND"}}`
	antigravityInBandStringNotFoundBody = `{"error":{"code":"NOT_FOUND","message":"Requested entity was not found."}}`
	antigravityExplicitModel404         = `{"error":{"code":404,"message":"model gemini-4-neon-xhigh not found","status":"NOT_FOUND"}}`
	antigravityStructuredTypeModel404   = `{"error":{"code":404,"type":"model_not_found","message":"Requested entity was not found.","status":"NOT_FOUND"}}`
	antigravityTypedErrorInfo404        = `{"error":{"code":404,"message":"Requested entity was not found.","status":"NOT_FOUND","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"MODEL_NOT_FOUND","domain":"aicode.googleapis.com"}]}}`
	antigravitySiblingArrayErrorInfo404 = `[{"error":{"code":404,"message":"Requested entity was not found.","status":"NOT_FOUND"}},{"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"MODEL_NOT_FOUND","domain":"aicode.googleapis.com"}]}]`
	antigravityRetryInfo90s404Body      = `{"error":{"code":404,"message":"Requested entity was not found.","status":"NOT_FOUND","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"90s"}]}}`
	antigravityRetryInfo0s404Body       = `{"error":{"code":404,"message":"Requested entity was not found.","status":"NOT_FOUND","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"0s"}]}}`
	antigravityRetryInfo0sThen90s404    = `[{"error":{"code":404,"message":"Requested entity was not found.","status":"NOT_FOUND","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"0s"}]}},{"details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"90s"}]}]`
	antigravitySiblingRetryInfo600s404  = `[{"error":{"code":404,"message":"Requested entity was not found.","status":"NOT_FOUND"}},{"details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"600s"}]}]`
	antigravitySiblingLocalized600s404  = `[{"error":{"code":404,"message":"Requested entity was not found.","status":"NOT_FOUND"}},{"details":[{"@type":"type.googleapis.com/google.rpc.LocalizedMessage","locale":"en-US","message":"Retry in 600s."}]}]`
	antigravityPartialNonTerminalSSE    = "data: " + `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"partial-only"}]}}]}}` + "\n\n"
	antigravityEmptyShellSSEBody        = "data: " + `{"response":{"candidates":[{"content":{"role":"model","parts":[]}}]}}` + "\n\n"
	antigravityTransientOKSSEBody       = "data: " + `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"recovered-404"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":3,"totalTokenCount":8}}}` + "\n\n"
	antigravityTransientOKJSONBody      = `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"recovered-404"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":3,"totalTokenCount":8}}}`
)

func installFakeTransientNotFoundClock(t *testing.T, start time.Time) func(time.Duration) {
	t.Helper()
	var mu sync.Mutex
	current := start
	prev := antigravityTransientNotFoundNow
	antigravityTransientNotFoundNow = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return current
	}
	t.Cleanup(func() {
		antigravityTransientNotFoundNow = prev
	})
	return func(d time.Duration) {
		mu.Lock()
		current = current.Add(d)
		mu.Unlock()
	}
}

func TestAntigravityTransientNotFoundMicroRetryAndManagerCooldown(t *testing.T) {
	reqPayload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)

	t.Run("stream_single_transient_404_recovers_via_micro_retry", func(t *testing.T) {
		resetAntigravityCreditsRetryState()
		t.Cleanup(resetAntigravityCreditsRetryState)
		sleeps := installFakeTPUSleeper(t, nil)

		var attempts atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			if attempts.Add(1) == 1 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(antigravityGenericNotFoundBody))
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(antigravityTransientOKSSEBody))
		}))
		defer server.Close()

		exec := NewAntigravityExecutor(&config.Config{})
		auth := newIssue7882Auth("ag-404-stream-recover", server.URL)
		t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

		streamRes, errStream := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "gemini-4-neon-xhigh",
			Payload: reqPayload,
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatAntigravity,
			Stream:         true,
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream(transient 404) err = %v, want transparent micro-retry recovery", errStream)
		}
		var out strings.Builder
		for ch := range streamRes.Chunks {
			if ch.Err != nil {
				t.Fatalf("stream chunk err = %v", ch.Err)
			}
			out.Write(ch.Payload)
		}
		if !strings.Contains(out.String(), "recovered-404") {
			t.Fatalf("stream output = %q, want recovered-404", out.String())
		}
		if attempts.Load() != 2 || !reflect.DeepEqual(*sleeps, []time.Duration{100 * time.Millisecond}) {
			t.Fatalf("attempts=%d sleeps=%v, want 2 attempts and [100ms]", attempts.Load(), *sleeps)
		}
	})

	t.Run("stream_in_band_grpc_5_and_string_code_not_found_recover_via_micro_retry", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			body string
		}{
			{name: "grpc_5", body: antigravityInBandGRPC5Body},
			{name: "string_code_NOT_FOUND", body: antigravityInBandStringNotFoundBody},
		} {
			t.Run(tc.name, func(t *testing.T) {
				resetAntigravityCreditsRetryState()
				t.Cleanup(resetAntigravityCreditsRetryState)
				sleeps := installFakeTPUSleeper(t, nil)

				var attempts atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.ReadAll(r.Body)
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					if attempts.Add(1) == 1 {
						_, _ = w.Write([]byte("data: " + tc.body + "\n\n"))
						return
					}
					_, _ = w.Write([]byte(antigravityTransientOKSSEBody))
				}))
				defer server.Close()

				exec := NewAntigravityExecutor(&config.Config{})
				auth := newIssue7882Auth("ag-404-inband-"+tc.name, server.URL)
				t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

				streamRes, errStream := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
					Model:   "gemini-4-neon-xhigh",
					Payload: reqPayload,
				}, cliproxyexecutor.Options{
					SourceFormat:   sdktranslator.FormatAntigravity,
					ResponseFormat: sdktranslator.FormatAntigravity,
					Stream:         true,
				})
				if errStream != nil {
					t.Fatalf("ExecuteStream(in-band %s) err = %v", tc.name, errStream)
				}
				var out strings.Builder
				for ch := range streamRes.Chunks {
					if ch.Err != nil {
						t.Fatalf("stream chunk err = %v", ch.Err)
					}
					out.Write(ch.Payload)
				}
				if !strings.Contains(out.String(), "recovered-404") {
					t.Fatalf("stream output = %q, want recovered-404", out.String())
				}
				if attempts.Load() != 2 || !reflect.DeepEqual(*sleeps, []time.Duration{100 * time.Millisecond}) {
					t.Fatalf("attempts=%d sleeps=%v, want 2 attempts and [100ms]", attempts.Load(), *sleeps)
				}
			})
		}
	})

	t.Run("execute_unary_transient_404_and_in_band_string_code_recover_via_micro_retry", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			status int
			body   string
		}{
			{name: "http_404", status: http.StatusNotFound, body: antigravityGenericNotFoundBody},
			{name: "http_200_in_band_string_code", status: http.StatusOK, body: antigravityInBandStringNotFoundBody},
		} {
			t.Run(tc.name, func(t *testing.T) {
				resetAntigravityCreditsRetryState()
				t.Cleanup(resetAntigravityCreditsRetryState)
				sleeps := installFakeTPUSleeper(t, nil)

				var attempts atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.ReadAll(r.Body)
					w.Header().Set("Content-Type", "application/json")
					if attempts.Add(1) == 1 {
						w.WriteHeader(tc.status)
						_, _ = w.Write([]byte(tc.body))
						return
					}
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(antigravityTransientOKJSONBody))
				}))
				defer server.Close()

				exec := NewAntigravityExecutor(&config.Config{})
				auth := newIssue7882Auth("ag-404-unary-"+tc.name, server.URL)
				t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

				resp, errExec := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
					Model:   "gemini-4-neon-xhigh",
					Payload: reqPayload,
				}, cliproxyexecutor.Options{
					SourceFormat:   sdktranslator.FormatAntigravity,
					ResponseFormat: sdktranslator.FormatAntigravity,
				})
				if errExec != nil {
					t.Fatalf("Execute(%s) err = %v", tc.name, errExec)
				}
				if !strings.Contains(string(resp.Payload), "recovered-404") {
					t.Fatalf("Execute payload = %q, want recovered-404", string(resp.Payload))
				}
				if attempts.Load() != 2 || !reflect.DeepEqual(*sleeps, []time.Duration{100 * time.Millisecond}) {
					t.Fatalf("attempts=%d sleeps=%v, want 2 attempts and [100ms]", attempts.Load(), *sleeps)
				}
			})
		}
	})

	t.Run("in_band_sibling_array_error_info_is_not_stripped_in_unary_and_stream_paths", func(t *testing.T) {
		t.Run("unary", func(t *testing.T) {
			resetAntigravityCreditsRetryState()
			t.Cleanup(resetAntigravityCreditsRetryState)
			sleeps := installFakeTPUSleeper(t, nil)

			var attempts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.ReadAll(r.Body)
				attempts.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(antigravitySiblingArrayErrorInfo404))
			}))
			defer server.Close()

			exec := NewAntigravityExecutor(&config.Config{})
			auth := newIssue7882Auth("ag-404-sibling-unary", server.URL)
			t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

			_, errExec := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
				Model:   "gemini-4-neon-xhigh",
				Payload: reqPayload,
			}, cliproxyexecutor.Options{
				SourceFormat:   sdktranslator.FormatAntigravity,
				ResponseFormat: sdktranslator.FormatAntigravity,
			})
			if errExec == nil {
				t.Fatal("Execute() error = nil, want 404")
			}
			if attempts.Load() != 1 || len(*sleeps) != 0 {
				t.Fatalf("attempts=%d sleeps=%v, want 1 attempt and 0 sleeps when sibling array element carries ErrorInfo", attempts.Load(), *sleeps)
			}
			var sErr statusErr
			if !errors.As(errExec, &sErr) || sErr.code != http.StatusNotFound || sErr.retryAfter != nil {
				t.Fatalf("Execute() err = %#v, want 404 with nil retryAfter (12h default)", errExec)
			}
		})

		t.Run("stream", func(t *testing.T) {
			resetAntigravityCreditsRetryState()
			t.Cleanup(resetAntigravityCreditsRetryState)
			sleeps := installFakeTPUSleeper(t, nil)

			var attempts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.ReadAll(r.Body)
				attempts.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("data: " + antigravitySiblingArrayErrorInfo404 + "\n\n"))
			}))
			defer server.Close()

			exec := NewAntigravityExecutor(&config.Config{})
			auth := newIssue7882Auth("ag-404-sibling-stream", server.URL)
			t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

			streamRes, errStream := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
				Model:   "gemini-4-neon-xhigh",
				Payload: reqPayload,
			}, cliproxyexecutor.Options{
				SourceFormat:   sdktranslator.FormatAntigravity,
				ResponseFormat: sdktranslator.FormatAntigravity,
				Stream:         true,
			})
			if errStream != nil {
				t.Fatalf("ExecuteStream() returned sync error = %v, want async stream chunk error", errStream)
			}
			var chunkErr error
			for ch := range streamRes.Chunks {
				if ch.Err != nil {
					chunkErr = ch.Err
				}
			}
			if chunkErr == nil {
				t.Fatal("stream chunk err = nil, want 404")
			}
			if attempts.Load() != 1 || len(*sleeps) != 0 {
				t.Fatalf("attempts=%d sleeps=%v, want 1 attempt and 0 sleeps when sibling array element carries ErrorInfo", attempts.Load(), *sleeps)
			}
			var sErr statusErr
			if !errors.As(chunkErr, &sErr) || sErr.code != http.StatusNotFound || sErr.retryAfter != nil {
				t.Fatalf("stream chunk err = %#v, want 404 with nil retryAfter (12h default)", chunkErr)
			}
		})
	})

	t.Run("continuation_leg_retry_allows_generic_404_and_rejects_non_transient_404", func(t *testing.T) {
		exec := NewAntigravityExecutor(&config.Config{})
		auth := newIssue7882Auth("ag-404-cont", "https://example.invalid")

		if retryable, _ := exec.shouldAntigravityContinuationLegRetryWithErr(context.Background(), auth, http.StatusNotFound, nil, []byte(antigravityGenericNotFoundBody), nil); !retryable {
			t.Fatal("shouldAntigravityContinuationLegRetryWithErr(generic 404) = false, want true")
		}
		if retryable, _ := exec.shouldAntigravityContinuationLegRetryWithErr(context.Background(), auth, http.StatusNotFound, nil, []byte(antigravityExplicitModel404), nil); retryable {
			t.Fatal("shouldAntigravityContinuationLegRetryWithErr(explicit model 404) = true, want false")
		}
		if retryable, _ := exec.shouldAntigravityContinuationLegRetryWithErr(context.Background(), auth, http.StatusNotFound, nil, []byte(antigravityStructuredTypeModel404), nil); retryable {
			t.Fatal("shouldAntigravityContinuationLegRetryWithErr(error.type model_not_found 404) = true, want false")
		}
		if retryable, _ := exec.shouldAntigravityContinuationLegRetryWithErr(context.Background(), auth, http.StatusNotFound, nil, []byte(antigravityTypedErrorInfo404), nil); retryable {
			t.Fatal("shouldAntigravityContinuationLegRetryWithErr(typed ErrorInfo 404) = true, want false")
		}
		// Non-404 continuation leg (503 with explicit 0s on actual error object) must NOT be blocked by an earlier sibling array element's 90s RetryInfo.
		sibling90Then503Zero := []byte(`[{"details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"90s"}]},{"error":{"code":503,"message":"unavailable","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"0s"}]}}]`)
		if retryable, delay := exec.shouldAntigravityContinuationLegRetryWithErr(context.Background(), auth, http.StatusServiceUnavailable, nil, sibling90Then503Zero, nil); !retryable || delay == nil || *delay != 0 {
			t.Fatalf("shouldAntigravityContinuationLegRetryWithErr(503 sibling 90s + error 0s) = (%v, %v), want (true, 0s)", retryable, delay)
		}
		// Continuation-leg 404 with sibling RetryInfo=600s exceeds the 60s continuation cap and must NOT retry.
		if retryable, _ := exec.shouldAntigravityContinuationLegRetryWithErr(context.Background(), auth, http.StatusNotFound, nil, []byte(antigravitySiblingRetryInfo600s404), nil); retryable {
			t.Fatal("shouldAntigravityContinuationLegRetryWithErr(404 sibling RetryInfo=600s) = true, want false")
		}
	})

	t.Run("empty_shell_frame_followed_by_in_band_404_does_not_reset_backoff", func(t *testing.T) {
		resetAntigravityCreditsRetryState()
		t.Cleanup(resetAntigravityCreditsRetryState)
		installFakeTPUSleeper(t, nil)

		start := time.Date(2026, 12, 31, 11, 0, 0, 0, time.UTC)
		advance := installFakeTransientNotFoundClock(t, start)

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(antigravityEmptyShellSSEBody))
			_, _ = w.Write([]byte("data: " + antigravityGenericNotFoundBody + "\n\n"))
		}))
		defer server.Close()

		exec := NewAntigravityExecutor(&config.Config{})
		auth := newIssue7882Auth("ag-404-empty-shell", server.URL)
		t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

		runStream := func() time.Duration {
			t.Helper()
			streamRes, errStream := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
				Model:   "gemini-4-neon-xhigh",
				Payload: reqPayload,
			}, cliproxyexecutor.Options{
				SourceFormat:   sdktranslator.FormatAntigravity,
				ResponseFormat: sdktranslator.FormatAntigravity,
				Stream:         true,
			})
			if errStream != nil {
				t.Fatalf("ExecuteStream() sync err = %v", errStream)
			}
			var chunkErr error
			for ch := range streamRes.Chunks {
				if ch.Err != nil {
					chunkErr = ch.Err
				}
			}
			var sErr statusErr
			if !errors.As(chunkErr, &sErr) || sErr.retryAfter == nil {
				t.Fatalf("chunkErr = %#v, want statusErr with retryAfter", chunkErr)
			}
			return *sErr.retryAfter
		}

		if got1 := runStream(); got1 != 30*time.Second {
			t.Fatalf("first shell+404 retryAfter = %s, want 30s", got1)
		}
		advance(30 * time.Second)
		if got2 := runStream(); got2 != 1*time.Minute {
			t.Fatalf("second shell+404 retryAfter = %s, want 1m (shell frame must not clear backoff)", got2)
		}
	})

	t.Run("mid_stream_cancel_after_partial_chunk_does_not_clear_backoff", func(t *testing.T) {
		resetAntigravityCreditsRetryState()
		t.Cleanup(resetAntigravityCreditsRetryState)

		start := time.Date(2026, 12, 31, 11, 15, 0, 0, time.UTC)
		advance := installFakeTransientNotFoundClock(t, start)

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher, _ := w.(http.Flusher)
			_, _ = w.Write([]byte(antigravityPartialNonTerminalSSE))
			if flusher != nil {
				flusher.Flush()
			}
			<-r.Context().Done()
		}))
		defer server.Close()

		exec := NewAntigravityExecutor(&config.Config{})
		auth := newIssue7882Auth("ag-404-midstream-cancel", server.URL)
		t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

		errUp1 := exec.applyAntigravityUpstreamError(context.Background(), auth, "gemini-4-neon-xhigh", false, antigravityReasoningReplayScope{}, http.StatusNotFound, nil, []byte(antigravityGenericNotFoundBody))
		var sErr1 statusErr
		if !errors.As(errUp1, &sErr1) || sErr1.retryAfter == nil || *sErr1.retryAfter != 30*time.Second {
			t.Fatalf("initial 404 = %#v, want 30s", errUp1)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		streamRes, errStream := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{
			Model:   "gemini-4-neon-xhigh",
			Payload: reqPayload,
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatAntigravity,
			Stream:         true,
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream() sync err = %v", errStream)
		}
		sawPartial := false
		for ch := range streamRes.Chunks {
			if len(ch.Payload) > 0 && !sawPartial {
				sawPartial = true
				cancel()
			}
		}
		if !sawPartial {
			t.Fatal("expected to observe partial non-terminal chunk before cancel")
		}

		advance(30 * time.Second)
		errUp2 := exec.applyAntigravityUpstreamError(context.Background(), auth, "gemini-4-neon-xhigh", false, antigravityReasoningReplayScope{}, http.StatusNotFound, nil, []byte(antigravityGenericNotFoundBody))
		var sErr2 statusErr
		if !errors.As(errUp2, &sErr2) || sErr2.retryAfter == nil || *sErr2.retryAfter != 1*time.Minute {
			t.Fatalf("404 after mid-stream cancel = %#v, want 1m (mid-stream cancel must not clear backoff)", errUp2)
		}
	})

	t.Run("post_terminal_cancel_still_clears_transient_404_backoff", func(t *testing.T) {
		resetAntigravityCreditsRetryState()
		t.Cleanup(resetAntigravityCreditsRetryState)

		start := time.Date(2026, 12, 31, 11, 20, 0, 0, time.UTC)
		advance := installFakeTransientNotFoundClock(t, start)

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher, _ := w.(http.Flusher)
			_, _ = w.Write([]byte(antigravityTransientOKSSEBody))
			if flusher != nil {
				flusher.Flush()
			}
			<-r.Context().Done()
		}))
		defer server.Close()

		exec := NewAntigravityExecutor(&config.Config{})
		auth := newIssue7882Auth("ag-404-post-terminal-cancel", server.URL)
		t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

		errUp1 := exec.applyAntigravityUpstreamError(context.Background(), auth, "gemini-4-neon-xhigh", false, antigravityReasoningReplayScope{}, http.StatusNotFound, nil, []byte(antigravityGenericNotFoundBody))
		var sErr1 statusErr
		if !errors.As(errUp1, &sErr1) || sErr1.retryAfter == nil || *sErr1.retryAfter != 30*time.Second {
			t.Fatalf("initial 404 = %#v, want 30s", errUp1)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		streamRes, errStream := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{
			Model:   "gemini-4-neon-xhigh",
			Payload: reqPayload,
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatAntigravity,
			Stream:         true,
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream() sync err = %v", errStream)
		}
		sawTerminal := false
		for ch := range streamRes.Chunks {
			if strings.Contains(string(ch.Payload), "recovered-404") && !sawTerminal {
				sawTerminal = true
				cancel()
			}
		}
		if !sawTerminal {
			t.Fatal("expected terminal chunk before cancel")
		}

		advance(30 * time.Second)
		errUp2 := exec.applyAntigravityUpstreamError(context.Background(), auth, "gemini-4-neon-xhigh", false, antigravityReasoningReplayScope{}, http.StatusNotFound, nil, []byte(antigravityGenericNotFoundBody))
		var sErr2 statusErr
		if !errors.As(errUp2, &sErr2) || sErr2.retryAfter == nil || *sErr2.retryAfter != 30*time.Second {
			t.Fatalf("404 after post-terminal cancel = %#v, want reset to 30s", errUp2)
		}
	})

	t.Run("count_tokens_success_does_not_clear_generation_backoff", func(t *testing.T) {
		resetAntigravityCreditsRetryState()
		t.Cleanup(resetAntigravityCreditsRetryState)

		start := time.Date(2026, 12, 31, 11, 30, 0, 0, time.UTC)
		advance := installFakeTransientNotFoundClock(t, start)

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"totalTokens":42}`))
		}))
		defer server.Close()

		exec := NewAntigravityExecutor(&config.Config{})
		auth := newIssue7882Auth("ag-404-count-tokens", server.URL)
		t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

		errUp1 := exec.applyAntigravityUpstreamError(context.Background(), auth, "gemini-4-neon-xhigh", false, antigravityReasoningReplayScope{}, http.StatusNotFound, nil, []byte(antigravityGenericNotFoundBody))
		var sErr1 statusErr
		if !errors.As(errUp1, &sErr1) || sErr1.retryAfter == nil || *sErr1.retryAfter != 30*time.Second {
			t.Fatalf("first 404 = %#v, want 30s", errUp1)
		}

		if _, errCT := exec.CountTokens(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "gemini-4-neon-xhigh",
			Payload: reqPayload,
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatAntigravity,
		}); errCT != nil {
			t.Fatalf("CountTokens() error = %v", errCT)
		}

		advance(30 * time.Second)
		errUp2 := exec.applyAntigravityUpstreamError(context.Background(), auth, "gemini-4-neon-xhigh", false, antigravityReasoningReplayScope{}, http.StatusNotFound, nil, []byte(antigravityGenericNotFoundBody))
		var sErr2 statusErr
		if !errors.As(errUp2, &sErr2) || sErr2.retryAfter == nil || *sErr2.retryAfter != 1*time.Minute {
			t.Fatalf("second 404 after CountTokens = %#v, want 1m (CountTokens must not reset generation backoff)", errUp2)
		}
	})

	t.Run("request_scoped_error_rules_override_transient_404_micro_retry_and_backoff", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			action string
		}{
			{name: "stop_and_cooldown", action: cliproxyauth.RequestScopedActionStopAndCooldown},
			{name: "stop", action: cliproxyauth.RequestScopedActionStop},
			{name: "continue_and_cooldown", action: cliproxyauth.RequestScopedActionContinueAndCooldown},
		} {
			t.Run(tc.name, func(t *testing.T) {
				resetAntigravityCreditsRetryState()
				t.Cleanup(resetAntigravityCreditsRetryState)

				cfg := &config.Config{
					OAuthRequestScopedErrors: map[string][]config.RequestScopedErrorRule{
						"antigravity": {{
							Status: http.StatusNotFound,
							Match:  []string{"Requested entity was not found"},
							Action: tc.action,
						}},
					},
				}
				exec := NewAntigravityExecutor(cfg)
				auth := newIssue7882Auth("ag-404-rule-"+tc.name, "https://example.invalid")
				ctx := cliproxyauth.WithRequestScopedErrorConfig(context.Background(), cfg)

				if retryable, _ := exec.shouldAntigravitySameAuthMicroRetry(ctx, auth, http.StatusNotFound, nil, []byte(antigravityGenericNotFoundBody)); retryable {
					t.Fatalf("shouldAntigravitySameAuthMicroRetry(%s) = true, want false", tc.action)
				}
				if retryable, _ := exec.shouldAntigravityContinuationLegRetryWithErr(ctx, auth, http.StatusNotFound, nil, []byte(antigravityGenericNotFoundBody), nil); retryable {
					t.Fatalf("shouldAntigravityContinuationLegRetryWithErr(%s) = true, want false", tc.action)
				}
				errUp := exec.applyAntigravityUpstreamError(ctx, auth, "gemini-4-neon-xhigh", false, antigravityReasoningReplayScope{}, http.StatusNotFound, nil, []byte(antigravityGenericNotFoundBody))
				var sErr statusErr
				if !errors.As(errUp, &sErr) {
					t.Fatalf("applyAntigravityUpstreamError(%s) = %T, want statusErr", tc.action, errUp)
				}
				if sErr.retryAfter != nil {
					t.Fatalf("applyAntigravityUpstreamError(%s) retryAfter = %v, want nil", tc.action, *sErr.retryAfter)
				}
				key, _ := antigravityTransientNotFoundKey(auth, "gemini-4-neon-xhigh")
				if _, loaded := antigravityTransientNotFoundBackoffByAuth.Load(key); loaded {
					t.Fatalf("backoff entry stored despite request-scoped rule %s", tc.action)
				}
			})
		}
	})

	t.Run("upstream_retry_after_and_retry_info_on_404_suppress_micro_retry_and_preserve_delay", func(t *testing.T) {
		resetAntigravityCreditsRetryState()
		t.Cleanup(resetAntigravityCreditsRetryState)

		exec := NewAntigravityExecutor(&config.Config{})
		auth := newIssue7882Auth("ag-404-retry-hints", "https://example.invalid")

		hdr600 := http.Header{"Retry-After": []string{"600"}}
		if retryable, _ := exec.shouldAntigravitySameAuthMicroRetry(context.Background(), auth, http.StatusNotFound, hdr600, []byte(antigravityGenericNotFoundBody)); retryable {
			t.Fatal("shouldAntigravitySameAuthMicroRetry(404 Retry-After=600) = true, want false")
		}
		errUp600 := exec.applyAntigravityUpstreamError(context.Background(), auth, "gemini-4-neon-xhigh", false, antigravityReasoningReplayScope{}, http.StatusNotFound, hdr600, []byte(antigravityGenericNotFoundBody))
		var sErr600 statusErr
		if !errors.As(errUp600, &sErr600) || sErr600.retryAfter == nil || *sErr600.retryAfter != 600*time.Second {
			t.Fatalf("applyAntigravityUpstreamError(Retry-After=600) = %#v, want retryAfter=600s", errUp600)
		}

		hdr90 := http.Header{"Retry-After": []string{"90"}}
		if retryable, _ := exec.shouldAntigravitySameAuthMicroRetry(context.Background(), auth, http.StatusNotFound, hdr90, []byte(antigravityGenericNotFoundBody)); retryable {
			t.Fatal("shouldAntigravitySameAuthMicroRetry(404 Retry-After=90) = true, want false")
		}
		errUp90 := exec.applyAntigravityUpstreamError(context.Background(), auth, "gemini-4-neon-xhigh", false, antigravityReasoningReplayScope{}, http.StatusNotFound, hdr90, []byte(antigravityGenericNotFoundBody))
		var sErr90 statusErr
		if !errors.As(errUp90, &sErr90) || sErr90.retryAfter == nil || *sErr90.retryAfter != 90*time.Second {
			t.Fatalf("applyAntigravityUpstreamError(Retry-After=90) = %#v, want retryAfter=90s", errUp90)
		}

		if retryable, _ := exec.shouldAntigravitySameAuthMicroRetry(context.Background(), auth, http.StatusNotFound, nil, []byte(antigravityRetryInfo90s404Body)); retryable {
			t.Fatal("shouldAntigravitySameAuthMicroRetry(404 RetryInfo=90s) = true, want false")
		}
		errInfo90 := exec.applyAntigravityUpstreamError(context.Background(), auth, "gemini-4-neon-xhigh", false, antigravityReasoningReplayScope{}, http.StatusNotFound, nil, []byte(antigravityRetryInfo90s404Body))
		var sErrInfo90 statusErr
		if !errors.As(errInfo90, &sErrInfo90) || sErrInfo90.retryAfter == nil || *sErrInfo90.retryAfter != 90*time.Second {
			t.Fatalf("applyAntigravityUpstreamError(RetryInfo=90s) = %#v, want retryAfter=90s", errInfo90)
		}

		if retryable, _ := exec.shouldAntigravitySameAuthMicroRetry(context.Background(), auth, http.StatusNotFound, nil, []byte(antigravitySiblingRetryInfo600s404)); retryable {
			t.Fatal("shouldAntigravitySameAuthMicroRetry(sibling array RetryInfo=600s) = true, want false")
		}
		errSibling600 := exec.applyAntigravityUpstreamError(context.Background(), auth, "gemini-4-neon-xhigh", false, antigravityReasoningReplayScope{}, http.StatusNotFound, nil, []byte(antigravitySiblingRetryInfo600s404))
		var sErrSibling600 statusErr
		if !errors.As(errSibling600, &sErrSibling600) || sErrSibling600.retryAfter == nil || *sErrSibling600.retryAfter != 600*time.Second {
			t.Fatalf("applyAntigravityUpstreamError(sibling array RetryInfo=600s) = %#v, want retryAfter=600s", errSibling600)
		}

		// Leading RetryInfo=0s must never mask a positive Retry-After header or subsequent RetryInfo=90s on 404.
		if retryable, _ := exec.shouldAntigravitySameAuthMicroRetry(context.Background(), auth, http.StatusNotFound, hdr90, []byte(antigravityRetryInfo0s404Body)); retryable {
			t.Fatal("shouldAntigravitySameAuthMicroRetry(404 RetryInfo=0s + Retry-After=90) = true, want false")
		}
		err0sWithHdr90 := exec.applyAntigravityUpstreamError(context.Background(), auth, "gemini-4-neon-xhigh", false, antigravityReasoningReplayScope{}, http.StatusNotFound, hdr90, []byte(antigravityRetryInfo0s404Body))
		var sErr0sWithHdr90 statusErr
		if !errors.As(err0sWithHdr90, &sErr0sWithHdr90) || sErr0sWithHdr90.retryAfter == nil || *sErr0sWithHdr90.retryAfter != 90*time.Second {
			t.Fatalf("applyAntigravityUpstreamError(RetryInfo=0s + Retry-After=90) = %#v, want retryAfter=90s", err0sWithHdr90)
		}

		if retryable, _ := exec.shouldAntigravitySameAuthMicroRetry(context.Background(), auth, http.StatusNotFound, nil, []byte(antigravityRetryInfo0sThen90s404)); retryable {
			t.Fatal("shouldAntigravitySameAuthMicroRetry(404 [RetryInfo=0s, RetryInfo=90s]) = true, want false")
		}
		err0sThen90s := exec.applyAntigravityUpstreamError(context.Background(), auth, "gemini-4-neon-xhigh", false, antigravityReasoningReplayScope{}, http.StatusNotFound, nil, []byte(antigravityRetryInfo0sThen90s404))
		var sErr0sThen90s statusErr
		if !errors.As(err0sThen90s, &sErr0sThen90s) || sErr0sThen90s.retryAfter == nil || *sErr0sThen90s.retryAfter != 90*time.Second {
			t.Fatalf("applyAntigravityUpstreamError([RetryInfo=0s, RetryInfo=90s]) = %#v, want retryAfter=90s", err0sThen90s)
		}

		// Sibling LocalizedMessage retry duration on 404 suppresses micro-retry/continuation retry and preserves 600s delay.
		if retryable, _ := exec.shouldAntigravitySameAuthMicroRetry(context.Background(), auth, http.StatusNotFound, nil, []byte(antigravitySiblingLocalized600s404)); retryable {
			t.Fatal("shouldAntigravitySameAuthMicroRetry(404 sibling LocalizedMessage=600s) = true, want false")
		}
		if retryable, _ := exec.shouldAntigravityContinuationLegRetryWithErr(context.Background(), auth, http.StatusNotFound, nil, []byte(antigravitySiblingLocalized600s404), nil); retryable {
			t.Fatal("shouldAntigravityContinuationLegRetryWithErr(404 sibling LocalizedMessage=600s) = true, want false")
		}
		errSiblingLocalized := exec.applyAntigravityUpstreamError(context.Background(), auth, "gemini-4-neon-xhigh", false, antigravityReasoningReplayScope{}, http.StatusNotFound, nil, []byte(antigravitySiblingLocalized600s404))
		var sErrSiblingLocalized statusErr
		if !errors.As(errSiblingLocalized, &sErrSiblingLocalized) || sErrSiblingLocalized.retryAfter == nil || *sErrSiblingLocalized.retryAfter != 600*time.Second {
			t.Fatalf("applyAntigravityUpstreamError(sibling LocalizedMessage=600s) = %#v, want retryAfter=600s", errSiblingLocalized)
		}
	})

	t.Run("escalating_ladder_burst_reuse_idle_reset_prune_scope_rotation_and_recovery_reset", func(t *testing.T) {
		resetAntigravityCreditsRetryState()
		t.Cleanup(resetAntigravityCreditsRetryState)

		start := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
		advance := installFakeTransientNotFoundClock(t, start)

		exec := NewAntigravityExecutor(&config.Config{})
		auth := newIssue7882Auth("ag-404-ladder", "https://example.invalid")
		auth.RegistrationEpoch = 1
		auth.CreatedAt = start
		auth.UpdatedAt = start

		callUpstream404 := func(targetAuth *cliproxyauth.Auth, model string, body string) (time.Duration, error) {
			errUp := exec.applyAntigravityUpstreamError(context.Background(), targetAuth, model, false, antigravityReasoningReplayScope{}, http.StatusNotFound, nil, []byte(body))
			var sErr statusErr
			if !errors.As(errUp, &sErr) {
				return 0, fmt.Errorf("applyAntigravityUpstreamError() = %T, want statusErr", errUp)
			}
			if sErr.retryAfter == nil {
				return -1, nil
			}
			return *sErr.retryAfter, nil
		}
		mustCallUpstream404 := func(targetAuth *cliproxyauth.Auth, model string, body string) time.Duration {
			t.Helper()
			d, errCall := callUpstream404(targetAuth, model, body)
			if errCall != nil {
				t.Fatal(errCall)
			}
			return d
		}

		// Full escalation ladder: 30s -> 1m -> 2m -> 4m -> 15m -> 1h -> 12h -> 12h.
		wantLadder := []time.Duration{
			30 * time.Second,
			1 * time.Minute,
			2 * time.Minute,
			4 * time.Minute,
			15 * time.Minute,
			1 * time.Hour,
			12 * time.Hour,
			12 * time.Hour,
		}
		for i, want := range wantLadder {
			got := mustCallUpstream404(auth, "gemini-4-neon-xhigh", antigravityGenericNotFoundBody)
			if got != want {
				t.Fatalf("step %d: retryAfter = %s, want %s", i, got, want)
			}
			// Concurrent burst within the open window must reuse remaining duration without advancing.
			if i == 0 {
				advance(10 * time.Second)
				const burstCount = 8
				var wg sync.WaitGroup
				gotBurst := make([]time.Duration, burstCount)
				gotErrs := make([]error, burstCount)
				for g := 0; g < burstCount; g++ {
					wg.Add(1)
					go func(idx int) {
						defer wg.Done()
						gotBurst[idx], gotErrs[idx] = callUpstream404(auth, "gemini-4-neon-xhigh", antigravityGenericNotFoundBody)
					}(g)
				}
				wg.Wait()
				for idx := range gotBurst {
					if gotErrs[idx] != nil {
						t.Fatalf("burst goroutine %d error: %v", idx, gotErrs[idx])
					}
					if gotBurst[idx] != 20*time.Second {
						t.Fatalf("burst goroutine %d: retryAfter = %s, want 20s remaining", idx, gotBurst[idx])
					}
				}
				advance(20 * time.Second)
				continue
			}
			advance(want)
		}

		// Credential scope rotation while previous scope's backoff window is actively open:
		// must evict old scope key and start rotated scope fresh at 30s.
		staleAuth := newIssue7882Auth("ag-404-rotate-live", "https://example.invalid")
		staleAuth.RegistrationEpoch = 1
		staleAuth.CreatedAt = start
		staleAuth.UpdatedAt = start
		if got1 := mustCallUpstream404(staleAuth, "gemini-4-neon-xhigh", antigravityGenericNotFoundBody); got1 != 30*time.Second {
			t.Fatalf("pre-rotation step 0 = %s, want 30s", got1)
		}
		advance(30 * time.Second)
		if got2 := mustCallUpstream404(staleAuth, "gemini-4-neon-xhigh", antigravityGenericNotFoundBody); got2 != 1*time.Minute {
			t.Fatalf("pre-rotation step 1 = %s, want 1m", got2)
		}
		oldScopeKey, _ := antigravityTransientNotFoundKey(staleAuth, "gemini-4-neon-xhigh")
		if _, loaded := antigravityTransientNotFoundBackoffByAuth.Load(oldScopeKey); !loaded {
			t.Fatal("expected old scope key present before rotation")
		}
		// Rotate while the 1m window is still actively open (only 10s elapsed).
		advance(10 * time.Second)
		rotated := staleAuth.Clone()
		rotated.RegistrationEpoch = 2
		rotated.Metadata["refresh_token"] = "refresh-rotated-scope-active"
		rotated.UpdatedAt = antigravityTransientNotFoundNow()
		if gotAfterRotation := mustCallUpstream404(rotated, "gemini-4-neon-xhigh", antigravityGenericNotFoundBody); gotAfterRotation != 30*time.Second {
			t.Fatalf("after active-window scope rotation: retryAfter = %s, want 30s", gotAfterRotation)
		}
		if _, stillLoaded := antigravityTransientNotFoundBackoffByAuth.Load(oldScopeKey); stillLoaded {
			t.Fatal("old scope backoff key was not deleted during scope rotation")
		}

		// Isolation: sibling model on the same auth starts fresh at 30s.
		if gotOther := mustCallUpstream404(auth, "gemini-helium", antigravityGenericNotFoundBody); gotOther != 30*time.Second {
			t.Fatalf("sibling model retryAfter = %s, want 30s", gotOther)
		}

		// Explicit model_not_found, structured type model_not_found, and typed ErrorInfo never attach escalating retryAfter.
		for _, nonTransient := range []struct {
			name string
			body string
		}{
			{name: "explicit_model_not_found", body: antigravityExplicitModel404},
			{name: "structured_type_model_not_found", body: antigravityStructuredTypeModel404},
			{name: "typed_error_info", body: antigravityTypedErrorInfo404},
		} {
			if got := mustCallUpstream404(auth, "gemini-other", nonTransient.body); got != -1 {
				t.Fatalf("%s retryAfter = %s, want nil", nonTransient.name, got)
			}
		}

		// Idle reset & opportunistic garbage collection of expired inactive entries:
		// gemini-helium currently has windowUntil = now + 30s, nextLevel = 1 (1m).
		inactiveAuth := newIssue7882Auth("ag-404-inactive-gc", "https://example.invalid")
		if gotInactive := mustCallUpstream404(inactiveAuth, "gemini-old", antigravityGenericNotFoundBody); gotInactive != 30*time.Second {
			t.Fatalf("inactive auth retryAfter = %s, want 30s", gotInactive)
		}
		inactiveKey, _ := antigravityTransientNotFoundKey(inactiveAuth, "gemini-old")

		advance(30*time.Second + 29*time.Minute + 59*time.Second)
		if gotBeforeIdle := mustCallUpstream404(auth, "gemini-helium", antigravityGenericNotFoundBody); gotBeforeIdle != 1*time.Minute {
			t.Fatalf("at 29m59s idle: retryAfter = %s, want 1m", gotBeforeIdle)
		}
		// Now advance 1m + 30m: gemini-helium resets to 30s AND inactiveAuth's expired entry is pruned.
		advance(1*time.Minute + 30*time.Minute)
		if gotAfterIdle := mustCallUpstream404(auth, "gemini-helium", antigravityGenericNotFoundBody); gotAfterIdle != 30*time.Second {
			t.Fatalf("at 30m idle: retryAfter = %s, want 30s", gotAfterIdle)
		}
		if _, stillPresent := antigravityTransientNotFoundBackoffByAuth.Load(inactiveKey); stillPresent {
			t.Fatal("expired inactive backoff entry was not pruned after idle threshold")
		}

		// Recovery reset: clearing on upstream success resets ladder back to 30s.
		advance(30 * time.Second)
		clearAntigravityTransientNotFoundBackoff(auth, "gemini-helium")
		if gotAfterRecovery := mustCallUpstream404(auth, "gemini-helium", antigravityGenericNotFoundBody); gotAfterRecovery != 30*time.Second {
			t.Fatalf("after recovery clear: retryAfter = %s, want 30s", gotAfterRecovery)
		}
	})

	t.Run("disable_cooling_skips_backoff_recording_and_keeps_0s_cooldown", func(t *testing.T) {
		resetAntigravityCreditsRetryState()
		t.Cleanup(resetAntigravityCreditsRetryState)

		exec := NewAntigravityExecutor(&config.Config{
			DisableCooling: true,
		})
		auth := newIssue7882Auth("ag-404-disable-cooling", "https://example.invalid")
		errUp := exec.applyAntigravityUpstreamError(context.Background(), auth, "gemini-4-neon-xhigh", false, antigravityReasoningReplayScope{}, http.StatusNotFound, nil, []byte(antigravityGenericNotFoundBody))
		var sErr statusErr
		if !errors.As(errUp, &sErr) {
			t.Fatalf("applyAntigravityUpstreamError() = %T, want statusErr", errUp)
		}
		if sErr.retryAfter != nil {
			t.Fatalf("disable-cooling retryAfter = %v, want nil", *sErr.retryAfter)
		}
		key, okKey := antigravityTransientNotFoundKey(auth, "gemini-4-neon-xhigh")
		if !okKey {
			t.Fatal("antigravityTransientNotFoundKey() = false")
		}
		if _, loaded := antigravityTransientNotFoundBackoffByAuth.Load(key); loaded {
			t.Fatal("backoff entry stored when disable-cooling is true, want skipped")
		}
	})

	t.Run("manager_stream_exhausted_transient_404_schedules_30s_cooldown_and_resets_on_recovery", func(t *testing.T) {
		resetAntigravityCreditsRetryState()
		t.Cleanup(resetAntigravityCreditsRetryState)
		sleeps := installFakeTPUSleeper(t, nil)

		var failMode atomic.Bool
		failMode.Store(true)
		var attempts atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			attempts.Add(1)
			if failMode.Load() {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(antigravityGenericNotFoundBody))
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(antigravityTransientOKSSEBody))
		}))
		defer server.Close()

		const (
			authID  = "ag-404-mgr-exhausted"
			modelID = "gemini-4-neon-xhigh"
		)
		cfg := &config.Config{}
		exec := NewAntigravityExecutor(cfg)
		auth := newIssue7882Auth(authID, server.URL)
		t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

		reg := registry.GetGlobalRegistry()
		reg.RegisterClient(authID, "antigravity", []*registry.ModelInfo{{ID: modelID, Object: "model", Type: "antigravity"}})
		t.Cleanup(func() { reg.UnregisterClient(authID) })

		mgr := cliproxyauth.NewManager(nil, nil, nil)
		mgr.SetConfig(cfg)
		mgr.RegisterExecutor(exec)
		if _, errReg := mgr.Register(cliproxyauth.WithSkipPersist(context.Background()), auth); errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}

		before := time.Now()
		_, errStream := mgr.ExecuteStream(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   modelID,
			Payload: reqPayload,
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatAntigravity,
			Stream:         true,
		})
		if errStream == nil {
			t.Fatal("ExecuteStream() error = nil, want 404 error after micro-retries exhaust")
		}
		var statusErrIface cliproxyexecutor.StatusError
		if !errors.As(errStream, &statusErrIface) || statusErrIface.StatusCode() != http.StatusNotFound {
			t.Fatalf("ExecuteStream() error = %v, want HTTP 404", errStream)
		}
		if attempts.Load() != 4 || !reflect.DeepEqual(*sleeps, []time.Duration{100 * time.Millisecond, 200 * time.Millisecond, 400 * time.Millisecond}) {
			t.Fatalf("attempts=%d sleeps=%v, want 4 attempts and [100ms 200ms 400ms]", attempts.Load(), *sleeps)
		}

		stored, okStored := mgr.GetByID(authID)
		if !okStored {
			t.Fatalf("GetByID(%q) = false", authID)
		}
		state := stored.ModelStates[modelID]
		if state == nil || !state.Unavailable {
			t.Fatalf("model state = %+v, want unavailable cooldown state", state)
		}
		cooldown := state.NextRetryAfter.Sub(before)
		if cooldown < 25*time.Second || cooldown > 45*time.Second {
			t.Fatalf("transient 404 cooldown = %s, want ~30s (not 12h)", cooldown)
		}

		// Direct recovery stream succeeds and clears the transient 404 backoff entry.
		failMode.Store(false)
		recStream, errRecover := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
			Model:   modelID,
			Payload: reqPayload,
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatAntigravity,
			Stream:         true,
		})
		if errRecover != nil {
			t.Fatalf("recovery ExecuteStream() err = %v", errRecover)
		}
		for ch := range recStream.Chunks {
			if ch.Err != nil {
				t.Fatalf("recovery chunk err = %v", ch.Err)
			}
		}
		key, okKey := antigravityTransientNotFoundKey(auth, modelID)
		if !okKey {
			t.Fatal("antigravityTransientNotFoundKey() = false")
		}
		if _, loaded := antigravityTransientNotFoundBackoffByAuth.Load(key); loaded {
			t.Fatal("backoff entry remained after successful stream recovery, want cleared")
		}
	})

	t.Run("explicit_model_not_found_structured_type_and_typed_error_info_keep_zero_retries_and_12h_cooldown", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			body string
		}{
			{name: "explicit_model_not_found", body: antigravityExplicitModel404},
			{name: "structured_type_model_not_found", body: antigravityStructuredTypeModel404},
			{name: "typed_error_info_denial", body: antigravityTypedErrorInfo404},
		} {
			t.Run(tc.name, func(t *testing.T) {
				resetAntigravityCreditsRetryState()
				t.Cleanup(resetAntigravityCreditsRetryState)
				sleeps := installFakeTPUSleeper(t, nil)

				var attempts atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.ReadAll(r.Body)
					attempts.Add(1)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusNotFound)
					_, _ = w.Write([]byte(tc.body))
				}))
				defer server.Close()

				authID := "ag-404-mgr-" + tc.name
				const modelID = "gemini-4-neon-xhigh"
				cfg := &config.Config{}
				exec := NewAntigravityExecutor(cfg)
				auth := newIssue7882Auth(authID, server.URL)
				t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

				reg := registry.GetGlobalRegistry()
				reg.RegisterClient(authID, "antigravity", []*registry.ModelInfo{{ID: modelID, Object: "model", Type: "antigravity"}})
				t.Cleanup(func() { reg.UnregisterClient(authID) })

				mgr := cliproxyauth.NewManager(nil, nil, nil)
				mgr.SetConfig(cfg)
				mgr.RegisterExecutor(exec)
				if _, errReg := mgr.Register(cliproxyauth.WithSkipPersist(context.Background()), auth); errReg != nil {
					t.Fatalf("Register() error = %v", errReg)
				}

				before := time.Now()
				_, errStream := mgr.ExecuteStream(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
					Model:   modelID,
					Payload: reqPayload,
				}, cliproxyexecutor.Options{
					SourceFormat:   sdktranslator.FormatAntigravity,
					ResponseFormat: sdktranslator.FormatAntigravity,
					Stream:         true,
				})
				if errStream == nil {
					t.Fatal("ExecuteStream() error = nil, want 404 error")
				}
				if attempts.Load() != 1 || len(*sleeps) != 0 {
					t.Fatalf("attempts=%d sleeps=%v, want 1 attempt and 0 sleeps", attempts.Load(), *sleeps)
				}
				stored, okStored := mgr.GetByID(authID)
				if !okStored {
					t.Fatalf("GetByID(%q) = false", authID)
				}
				state := stored.ModelStates[modelID]
				if state == nil || !state.Unavailable {
					t.Fatalf("model state = %+v, want unavailable cooldown state", state)
				}
				cooldown := state.NextRetryAfter.Sub(before)
				if cooldown < 11*time.Hour+55*time.Minute {
					t.Fatalf("cooldown = %s, want ~12h", cooldown)
				}
			})
		}
	})
}
