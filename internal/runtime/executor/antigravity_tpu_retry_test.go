package executor

import (
	"bytes"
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
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type failingBodyReadCloser struct {
	prefix []byte
	read   bool
	err    error
}

func (f *failingBodyReadCloser) Read(p []byte) (int, error) {
	if !f.read && len(f.prefix) > 0 {
		f.read = true
		n := copy(p, f.prefix)
		f.prefix = f.prefix[n:]
		if len(f.prefix) > 0 {
			f.read = false
		}
		return n, nil
	}
	return 0, f.err
}

func (f *failingBodyReadCloser) Close() error { return nil }

func installFakeTPUSleeper(t *testing.T, fn func(ctx context.Context, d time.Duration) error) *[]time.Duration {
	t.Helper()
	var mu sync.Mutex
	var sleeps []time.Duration
	prev := antigravityTPURetrySleep
	antigravityTPURetrySleep = func(ctx context.Context, d time.Duration) error {
		mu.Lock()
		sleeps = append(sleeps, d)
		mu.Unlock()
		if fn != nil {
			return fn(ctx, d)
		}
		if ctx != nil {
			return ctx.Err()
		}
		return nil
	}
	t.Cleanup(func() {
		antigravityTPURetrySleep = prev
	})
	return &sleeps
}

func TestAntigravityTPUTransientErrorsRetrySameAuth(t *testing.T) {
	all14Markers := []string{
		"PREFILL_QUEUE_OVERLOADED",
		"Overloaded prefill queue",
		"PREFILL_QUEUE_PREEMPTED",
		"Overloaded local recovery queue",
		"OVERLOADED_TOO_MANY_RETRIES_PER_REQUEST",
		"OVERLOADED_TOO_MANY_RETRIES_PER_STUB",
		"Thread is cancelled before we get prefill results",
		"Pony address resolution failed",
		"DECODE_PREEMPTED",
		"Preempted out of decode queue",
		"TPU device returned error",
		"TPU_EXECUTE_ERROR",
		"THROTTLED_TASK_LIMIT",
		"incomplete envelope: unexpected EOF",
	}

	reqPayload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
	okUnaryBody := `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"recovered"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1,"totalTokenCount":2}}}`
	okSSEBody := "data: " + okUnaryBody + "\n\n"

	t.Run("all 14 verbatim strings match helper and retry on Execute across 503/500/429", func(t *testing.T) {
		statuses := []int{http.StatusServiceUnavailable, http.StatusInternalServerError, http.StatusTooManyRequests}
		for idx, marker := range all14Markers {
			status := statuses[idx%len(statuses)]
			t.Run(fmt.Sprintf("%02d_%d_%s", idx+1, status, strings.ReplaceAll(marker, " ", "_")), func(t *testing.T) {
				if !helps.IsAntigravityTPURetryableError([]byte(marker), nil) {
					t.Fatalf("IsAntigravityTPURetryableError(%q, nil) = false, want true", marker)
				}
				if !helps.IsAntigravityTPURetryableError(nil, errors.New(marker)) {
					t.Fatalf("IsAntigravityTPURetryableError(nil, %q) = false, want true", marker)
				}

				sleeps := installFakeTPUSleeper(t, nil)
				var attempts atomic.Int32
				var bodiesMu sync.Mutex
				var seenBodies [][]byte

				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					b, _ := io.ReadAll(r.Body)
					bodiesMu.Lock()
					seenBodies = append(seenBodies, b)
					bodiesMu.Unlock()

					n := attempts.Add(1)
					w.Header().Set("Content-Type", "application/json")
					if n <= 2 {
						w.WriteHeader(status)
						if idx%2 == 0 {
							_, _ = fmt.Fprintf(w, `{"error":{"code":%d,"status":"UNAVAILABLE","message":%q}}`, status, marker)
						} else {
							_, _ = fmt.Fprintf(w, `[{"error":{"code":%d,"status":"UNAVAILABLE","message":%q}}]`, status, marker)
						}
						return
					}
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(okUnaryBody))
				}))
				defer server.Close()

				exec := NewAntigravityExecutor(&config.Config{})
				auth := newIssue7882Auth(fmt.Sprintf("tpu-retry-exec-%d", idx), server.URL)
				t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

				resp, errExec := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
					Model:   "gemini-4-argon",
					Payload: reqPayload,
				}, cliproxyexecutor.Options{
					SourceFormat:   sdktranslator.FormatAntigravity,
					ResponseFormat: sdktranslator.FormatAntigravity,
				})
				if errExec != nil {
					t.Fatalf("Execute() error = %v, want recovery on attempt 3", errExec)
				}
				if !strings.Contains(string(resp.Payload), "recovered") {
					t.Fatalf("Execute() payload = %q, want recovered response", string(resp.Payload))
				}
				if got := attempts.Load(); got != 3 {
					t.Fatalf("attempts = %d, want 3", got)
				}
				wantSleeps := []time.Duration{100 * time.Millisecond, 200 * time.Millisecond}
				if !reflect.DeepEqual(*sleeps, wantSleeps) {
					t.Fatalf("sleeps = %v, want %v", *sleeps, wantSleeps)
				}
				if len(seenBodies) != 3 || len(seenBodies[0]) == 0 || !bytes.Equal(seenBodies[0], seenBodies[1]) || !bytes.Equal(seenBodies[0], seenBodies[2]) {
					t.Fatalf("retry request bodies were not fresh identical copies: lens=%d,%d,%d", len(seenBodies[0]), len(seenBodies[1]), len(seenBodies[2]))
				}
			})
		}
	})

	t.Run("max 3 retries exhausted with exact 100ms 200ms 400ms backoff across Execute, executeClaudeNonStream, and ExecuteStream", func(t *testing.T) {
		wantSleeps := []time.Duration{100 * time.Millisecond, 200 * time.Millisecond, 400 * time.Millisecond}
		err503 := `{"error":{"code":503,"status":"UNAVAILABLE","message":"PREFILL_QUEUE_OVERLOADED"}}`

		t.Run("Execute", func(t *testing.T) {
			sleeps := installFakeTPUSleeper(t, nil)
			var attempts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.ReadAll(r.Body)
				attempts.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(err503))
			}))
			defer server.Close()

			exec := NewAntigravityExecutor(&config.Config{})
			auth := newIssue7882Auth("tpu-exhaust-exec", server.URL)
			t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

			_, errExec := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
				Model:   "gemini-4-argon",
				Payload: reqPayload,
			}, cliproxyexecutor.Options{
				SourceFormat:   sdktranslator.FormatAntigravity,
				ResponseFormat: sdktranslator.FormatAntigravity,
			})
			var sErr statusErr
			if !errors.As(errExec, &sErr) || sErr.StatusCode() != http.StatusServiceUnavailable {
				t.Fatalf("Execute() err = %#v, want 503 statusErr", errExec)
			}
			if got := attempts.Load(); got != 4 {
				t.Fatalf("attempts = %d, want 4 (1 initial + 3 retries)", got)
			}
			if !reflect.DeepEqual(*sleeps, wantSleeps) {
				t.Fatalf("sleeps = %v, want %v", *sleeps, wantSleeps)
			}
		})

		t.Run("executeClaudeNonStream_inband_sse", func(t *testing.T) {
			sleeps := installFakeTPUSleeper(t, nil)
			var attempts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.ReadAll(r.Body)
				attempts.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = fmt.Fprintf(w, "data: %s\n\n", err503)
			}))
			defer server.Close()

			exec := NewAntigravityExecutor(&config.Config{})
			auth := newIssue7882Auth("tpu-exhaust-claude", server.URL)
			t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

			_, errExec := exec.executeClaudeNonStream(context.Background(), auth, cliproxyexecutor.Request{
				Model:   "claude-sonnet-4-6",
				Payload: reqPayload,
			}, cliproxyexecutor.Options{
				SourceFormat:   sdktranslator.FormatAntigravity,
				ResponseFormat: sdktranslator.FormatAntigravity,
			})
			var sErr statusErr
			if !errors.As(errExec, &sErr) || sErr.StatusCode() != http.StatusServiceUnavailable {
				t.Fatalf("executeClaudeNonStream() err = %#v, want 503 statusErr", errExec)
			}
			if got := attempts.Load(); got != 4 {
				t.Fatalf("attempts = %d, want 4 (1 initial + 3 retries)", got)
			}
			if !reflect.DeepEqual(*sleeps, wantSleeps) {
				t.Fatalf("sleeps = %v, want %v", *sleeps, wantSleeps)
			}
		})

		t.Run("ExecuteStream_pre_first_byte_inband_and_http", func(t *testing.T) {
			sleeps := installFakeTPUSleeper(t, nil)
			var attempts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.ReadAll(r.Body)
				n := attempts.Add(1)
				if n == 1 {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = w.Write([]byte(err503))
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = fmt.Fprintf(w, "data: [%s]\n\n", err503)
			}))
			defer server.Close()

			exec := NewAntigravityExecutor(&config.Config{})
			auth := newIssue7882Auth("tpu-exhaust-stream", server.URL)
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
				t.Fatalf("ExecuteStream() immediate err = %v, want stream chunk err after attempt 2+", errStream)
			}
			var chunkErr error
			for ch := range streamRes.Chunks {
				if ch.Err != nil {
					chunkErr = ch.Err
				}
			}
			var sErr statusErr
			if !errors.As(chunkErr, &sErr) || sErr.StatusCode() != http.StatusServiceUnavailable {
				t.Fatalf("stream chunk err = %#v, want 503 statusErr", chunkErr)
			}
			if got := attempts.Load(); got != 4 {
				t.Fatalf("attempts = %d, want 4 (1 initial + 3 retries across Phase 1 + Phase 2)", got)
			}
			if !reflect.DeepEqual(*sleeps, wantSleeps) {
				t.Fatalf("sleeps = %v, want %v", *sleeps, wantSleeps)
			}
		})
	})

	t.Run("ExecuteStream recovers on attempt 2 after pre-first-byte unexpected EOF", func(t *testing.T) {
		sleeps := installFakeTPUSleeper(t, nil)
		var attempts atomic.Int32
		rt := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			b, _ := io.ReadAll(r.Body)
			if len(b) == 0 {
				t.Errorf("attempt received empty request body")
			}
			n := attempts.Add(1)
			if n == 1 {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       &failingBodyReadCloser{err: errors.New("incomplete envelope: unexpected EOF")},
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(okSSEBody)),
			}, nil
		})

		exec := NewAntigravityExecutor(&config.Config{})
		auth := newIssue7882Auth("tpu-stream-eof-recover", "https://example.invalid")
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", rt)

		streamRes, errStream := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{
			Model:   "gemini-4-argon",
			Payload: reqPayload,
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatAntigravity,
			Stream:         true,
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream() err = %v, want nil", errStream)
		}
		var out strings.Builder
		for ch := range streamRes.Chunks {
			if ch.Err != nil {
				t.Fatalf("unexpected stream chunk err = %v", ch.Err)
			}
			out.Write(ch.Payload)
		}
		if !strings.Contains(out.String(), "recovered") {
			t.Fatalf("stream output = %q, want recovered", out.String())
		}
		if got := attempts.Load(); got != 2 {
			t.Fatalf("attempts = %d, want 2", got)
		}
		if !reflect.DeepEqual(*sleeps, []time.Duration{100 * time.Millisecond}) {
			t.Fatalf("sleeps = %v, want [100ms]", *sleeps)
		}
	})

	t.Run("ExecuteStream NEVER retries after any chunk was already emitted to client", func(t *testing.T) {
		firstChunkSSE := `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"partial"}]}}]}}` + "\n\n"
		cases := []struct {
			name string
			body io.ReadCloser
		}{
			{
				name: "post_first_byte_inband_decode_preempted",
				body: io.NopCloser(strings.NewReader(firstChunkSSE + `data: {"error":{"code":503,"status":"UNAVAILABLE","message":"DECODE_PREEMPTED"}}` + "\n\n")),
			},
			{
				name: "post_first_byte_incomplete_envelope_eof",
				body: &failingBodyReadCloser{
					prefix: []byte(firstChunkSSE),
					err:    errors.New("incomplete envelope: unexpected EOF"),
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				sleeps := installFakeTPUSleeper(t, nil)
				var attempts atomic.Int32
				rt := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
					_, _ = io.ReadAll(r.Body)
					attempts.Add(1)
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
						Body:       tc.body,
					}, nil
				})

				exec := NewAntigravityExecutor(&config.Config{})
				auth := newIssue7882Auth("tpu-no-retry-after-emit-"+tc.name, "https://example.invalid")
				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", rt)

				streamRes, errStream := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{
					Model:   "gemini-4-argon",
					Payload: reqPayload,
				}, cliproxyexecutor.Options{
					SourceFormat:   sdktranslator.FormatAntigravity,
					ResponseFormat: sdktranslator.FormatAntigravity,
					Stream:         true,
				})
				if errStream != nil {
					t.Fatalf("ExecuteStream() immediate err = %v, want nil", errStream)
				}
				var sawPayload bool
				var sawErr error
				for ch := range streamRes.Chunks {
					if len(ch.Payload) > 0 && strings.Contains(string(ch.Payload), "partial") {
						sawPayload = true
					}
					if ch.Err != nil {
						sawErr = ch.Err
					}
				}
				if !sawPayload {
					t.Fatal("expected partial payload chunk to reach client")
				}
				if sawErr == nil {
					t.Fatal("expected terminal stream error after emitted chunk")
				}
				if got := attempts.Load(); got != 1 {
					t.Fatalf("attempts = %d, want 1 (ZERO retries after any chunk emitted!)", got)
				}
				if len(*sleeps) != 0 {
					t.Fatalf("sleeps = %v, want empty (ZERO retries after any chunk emitted!)", *sleeps)
				}
			})
		}
	})

	t.Run("ctx cancellation during backoff aborts immediately without extra attempt", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		sleeps := installFakeTPUSleeper(t, func(sleepCtx context.Context, _ time.Duration) error {
			cancel()
			return sleepCtx.Err()
		})
		var attempts atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			attempts.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"code":503,"message":"TPU_EXECUTE_ERROR"}}`))
		}))
		defer server.Close()

		exec := NewAntigravityExecutor(&config.Config{})
		auth := newIssue7882Auth("tpu-cancel-backoff", server.URL)
		t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

		_, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
			Model:   "gemini-4-argon",
			Payload: reqPayload,
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatAntigravity,
		})
		if !errors.Is(errExec, context.Canceled) {
			t.Fatalf("Execute() err = %v, want context.Canceled", errExec)
		}
		if got := attempts.Load(); got != 1 {
			t.Fatalf("attempts = %d, want 1", got)
		}
		if !reflect.DeepEqual(*sleeps, []time.Duration{100 * time.Millisecond}) {
			t.Fatalf("sleeps = %v, want [100ms]", *sleeps)
		}
	})

	t.Run("short RATE_LIMIT_EXCEEDED retries same auth while non-TPU 503 and long 429 do not retry", func(t *testing.T) {
		sleeps := installFakeTPUSleeper(t, nil)
		var attempts atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			n := attempts.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if n == 1 {
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED"},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"0.05s"}]}}`))
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(okUnaryBody))
		}))
		defer server.Close()

		exec := NewAntigravityExecutor(&config.Config{})
		auth := newIssue7882Auth("tpu-short-429-recover", server.URL)
		t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

		resp, errExec := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "gemini-4-argon",
			Payload: reqPayload,
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatAntigravity,
		})
		if errExec != nil || !strings.Contains(string(resp.Payload), "recovered") {
			t.Fatalf("Execute(short 429) = (%q, %v), want recovered", string(resp.Payload), errExec)
		}
		if got := attempts.Load(); got != 2 {
			t.Fatalf("attempts = %d, want 2", got)
		}
		if !reflect.DeepEqual(*sleeps, []time.Duration{50 * time.Millisecond}) {
			t.Fatalf("sleeps = %v, want [50ms]", *sleeps)
		}

		// Non-TPU plain 503 must NOT trigger same-auth micro-retry.
		sleepsPlain := installFakeTPUSleeper(t, nil)
		var plainAttempts atomic.Int32
		plainServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			plainAttempts.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"code":503,"status":"UNAVAILABLE","message":"generic backend unavailable"}}`))
		}))
		defer plainServer.Close()

		plainAuth := newIssue7882Auth("tpu-plain-503-no-retry", plainServer.URL)
		t.Cleanup(func() { closeAntigravityAuthIdleTransports(plainAuth) })

		_, errPlain := exec.Execute(context.Background(), plainAuth, cliproxyexecutor.Request{
			Model:   "gemini-4-argon",
			Payload: reqPayload,
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatAntigravity,
		})
		if errPlain == nil {
			t.Fatal("Execute(plain 503) err = nil, want 503 error")
		}
		if got := plainAttempts.Load(); got != 1 || len(*sleepsPlain) != 0 {
			t.Fatalf("plain 503 triggered unexpected retries: attempts=%d sleeps=%v", got, *sleepsPlain)
		}
	})

	t.Run("default sleeper honors canceled ctx and zero duration without waiting", func(t *testing.T) {
		if errZero := defaultAntigravityTPURetrySleep(context.Background(), 0); errZero != nil {
			t.Fatalf("defaultAntigravityTPURetrySleep(0) = %v, want nil", errZero)
		}
		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		if errCancel := defaultAntigravityTPURetrySleep(canceledCtx, time.Hour); !errors.Is(errCancel, context.Canceled) {
			t.Fatalf("defaultAntigravityTPURetrySleep(canceled) = %v, want context.Canceled", errCancel)
		}
	})

	t.Run("payload override rules remain final barrier across TPU retries", func(t *testing.T) {
		sleeps := installFakeTPUSleeper(t, nil)
		var attempts atomic.Int32
		var bodiesMu sync.Mutex
		var seenBodies [][]byte

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			bodiesMu.Lock()
			seenBodies = append(seenBodies, b)
			bodiesMu.Unlock()
			if attempts.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":{"code":503,"message":"PREFILL_QUEUE_OVERLOADED"}}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(okUnaryBody))
		}))
		defer server.Close()

		cfg := &config.Config{
			Payload: config.PayloadConfig{
				Override: []config.PayloadRule{
					{
						Models: []config.PayloadModelRule{{Name: "gemini-4-argon", Protocol: "antigravity"}},
						Params: map[string]any{"request.generationConfig.temperature": 0.25},
					},
				},
			},
		}
		exec := NewAntigravityExecutor(cfg)
		auth := newIssue7882Auth("tpu-payload-barrier", server.URL)
		t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

		_, errExec := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "gemini-4-argon",
			Payload: reqPayload,
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatAntigravity,
		})
		if errExec != nil {
			t.Fatalf("Execute() error = %v, want nil", errExec)
		}
		if len(*sleeps) != 1 || len(seenBodies) != 2 {
			t.Fatalf("sleeps=%v bodies=%d, want 1 sleep and 2 bodies", *sleeps, len(seenBodies))
		}
		if !bytes.Equal(seenBodies[0], seenBodies[1]) || !strings.Contains(string(seenBodies[1]), "0.25") {
			t.Fatalf("retry payload broke final barrier: body0=%s body1=%s", string(seenBodies[0]), string(seenBodies[1]))
		}
	})

	t.Run("apply_patch stream retries pre-first-byte unexpected EOF without emitting response.failed", func(t *testing.T) {
		sleeps := installFakeTPUSleeper(t, nil)
		var attempts atomic.Int32
		patchSSE := `data: {"response":` + executorPatchResponse + "}\n\n"
		rt := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			_, _ = io.ReadAll(r.Body)
			if attempts.Add(1) == 1 {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "X-Request-Id": []string{"patch-attempt-1"}},
					Body:       &failingBodyReadCloser{err: errors.New("incomplete envelope: unexpected EOF")},
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "X-Request-Id": []string{"patch-attempt-2"}},
				Body:       io.NopCloser(strings.NewReader(patchSSE)),
			}, nil
		})

		exec := NewAntigravityExecutor(&config.Config{})
		auth := newIssue7882Auth("tpu-apply-patch-eof", "https://example.invalid")
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", rt)

		req := cliproxyexecutor.Request{
			Model:   "gemini-3.1-pro-preview",
			Payload: []byte(executorPatchRequest),
		}
		streamRes, errStream := exec.ExecuteStream(ctx, auth, req, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatOpenAIResponse,
			ResponseFormat:  sdktranslator.FormatOpenAIResponse,
			OriginalRequest: req.Payload,
			Stream:          true,
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream(apply_patch) err = %v, want nil", errStream)
		}
		var out strings.Builder
		for ch := range streamRes.Chunks {
			if ch.Err != nil {
				t.Fatalf("ExecuteStream(apply_patch) chunk err = %v, want recovery on attempt 2", ch.Err)
			}
			out.Write(ch.Payload)
		}
		if strings.Contains(out.String(), "response.failed") {
			t.Fatalf("apply_patch stream emitted response.failed before TPU retry: %s", out.String())
		}
		if !strings.Contains(out.String(), "Begin Patch") {
			t.Fatalf("apply_patch stream output missing recovered patch payload: %s", out.String())
		}
		if got := attempts.Load(); got != 2 {
			t.Fatalf("attempts = %d, want 2", got)
		}
		if !reflect.DeepEqual(*sleeps, []time.Duration{100 * time.Millisecond}) {
			t.Fatalf("sleeps = %v, want [100ms]", *sleeps)
		}
		if gotID := streamRes.Headers.Get("X-Request-Id"); gotID != "patch-attempt-2" {
			t.Fatalf("StreamResult.Headers[X-Request-Id] = %q, want patch-attempt-2", gotID)
		}
	})

	t.Run("ExecuteStream returns winning attempt Headers after pre-first-byte retry on in-band error and EOF", func(t *testing.T) {
		cases := []struct {
			name      string
			firstResp func() *http.Response
		}{
			{
				name: "inband_decode_preempted",
				firstResp: func() *http.Response {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "X-Request-Id": []string{"attempt-1"}},
						Body:       io.NopCloser(strings.NewReader(`data: [{"error":{"code":14,"status":"UNAVAILABLE","message":"DECODE_PREEMPTED"}}]` + "\n\n")),
					}
				},
			},
			{
				name: "pre_first_byte_eof",
				firstResp: func() *http.Response {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "X-Request-Id": []string{"attempt-1"}},
						Body:       &failingBodyReadCloser{err: errors.New("incomplete envelope: unexpected EOF")},
					}
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				sleeps := installFakeTPUSleeper(t, nil)
				var attempts atomic.Int32
				rt := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
					_, _ = io.ReadAll(r.Body)
					if attempts.Add(1) == 1 {
						return tc.firstResp(), nil
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "X-Request-Id": []string{"attempt-2"}},
						Body:       io.NopCloser(strings.NewReader(okSSEBody)),
					}, nil
				})

				exec := NewAntigravityExecutor(&config.Config{})
				auth := newIssue7882Auth("tpu-headers-"+tc.name, "https://example.invalid")
				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", rt)

				streamRes, errStream := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{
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
				if gotID := streamRes.Headers.Get("X-Request-Id"); gotID != "attempt-2" {
					t.Fatalf("StreamResult.Headers[X-Request-Id] = %q, want attempt-2", gotID)
				}
				var out strings.Builder
				for ch := range streamRes.Chunks {
					if ch.Err != nil {
						t.Fatalf("unexpected chunk err = %v", ch.Err)
					}
					out.Write(ch.Payload)
				}
				if !strings.Contains(out.String(), "recovered") {
					t.Fatalf("stream output = %q, want recovered", out.String())
				}
				if attempts.Load() != 2 || len(*sleeps) != 1 {
					t.Fatalf("attempts=%d sleeps=%v, want 2 attempts and 1 sleep", attempts.Load(), *sleeps)
				}
			})
		}
	})

	t.Run("in-band numeric gRPC codes 14 and 8 map to HTTP 503 and 429 across Execute, executeClaudeNonStream, and ExecuteStream", func(t *testing.T) {
		grpc14Body := `[{"error":{"code":14,"status":"UNAVAILABLE","message":"DECODE_PREEMPTED"}}]`
		grpc8Body := `[{"error":{"code":8,"status":"RESOURCE_EXHAUSTED","message":"Quota exhausted","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED"}]}}]`

		for _, mode := range []string{"Execute", "executeClaudeNonStream", "ExecuteStream"} {
			t.Run("grpc14_retry_recover/"+mode, func(t *testing.T) {
				sleeps := installFakeTPUSleeper(t, nil)
				var attempts atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.ReadAll(r.Body)
					n := attempts.Add(1)
					if mode == "Execute" {
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusOK)
						if n == 1 {
							_, _ = w.Write([]byte(grpc14Body))
							return
						}
						_, _ = w.Write([]byte(okUnaryBody))
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					if n == 1 {
						_, _ = fmt.Fprintf(w, "data: %s\n\n", grpc14Body)
						return
					}
					_, _ = w.Write([]byte(okSSEBody))
				}))
				defer server.Close()

				exec := NewAntigravityExecutor(&config.Config{})
				auth := newIssue7882Auth("tpu-grpc14-"+mode, server.URL)
				t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

				opts := cliproxyexecutor.Options{
					SourceFormat:   sdktranslator.FormatAntigravity,
					ResponseFormat: sdktranslator.FormatAntigravity,
					Stream:         mode == "ExecuteStream",
				}
				var out string
				switch mode {
				case "Execute":
					resp, errRun := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{Model: "gemini-4-argon", Payload: reqPayload}, opts)
					if errRun != nil {
						t.Fatalf("Execute(grpc14) error = %v, want recovery on attempt 2", errRun)
					}
					out = string(resp.Payload)
				case "executeClaudeNonStream":
					resp, errRun := exec.executeClaudeNonStream(context.Background(), auth, cliproxyexecutor.Request{Model: "claude-sonnet-4-6", Payload: reqPayload}, opts)
					if errRun != nil {
						t.Fatalf("executeClaudeNonStream(grpc14) error = %v, want recovery on attempt 2", errRun)
					}
					out = string(resp.Payload)
				case "ExecuteStream":
					streamRes, errRun := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{Model: "gemini-4-argon", Payload: reqPayload}, opts)
					if errRun != nil {
						t.Fatalf("ExecuteStream(grpc14) error = %v", errRun)
					}
					for ch := range streamRes.Chunks {
						if ch.Err != nil {
							t.Fatalf("ExecuteStream(grpc14) chunk err = %v", ch.Err)
						}
						out += string(ch.Payload)
					}
				}
				if !strings.Contains(out, "recovered") {
					t.Fatalf("%s payload = %q, want recovered", mode, out)
				}
				if attempts.Load() != 2 || len(*sleeps) != 1 {
					t.Fatalf("%s attempts=%d sleeps=%v, want 2 attempts and 1 sleep", mode, attempts.Load(), *sleeps)
				}
			})

			t.Run("grpc8_maps_to_429/"+mode, func(t *testing.T) {
				sleeps := installFakeTPUSleeper(t, nil)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.ReadAll(r.Body)
					if mode == "Execute" {
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusOK)
						_, _ = w.Write([]byte(grpc8Body))
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					_, _ = fmt.Fprintf(w, "data: %s\n\n", grpc8Body)
				}))
				defer server.Close()

				exec := NewAntigravityExecutor(&config.Config{})
				auth := newIssue7882Auth("tpu-grpc8-"+mode, server.URL)
				t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

				opts := cliproxyexecutor.Options{
					SourceFormat:   sdktranslator.FormatAntigravity,
					ResponseFormat: sdktranslator.FormatAntigravity,
					Stream:         mode == "ExecuteStream",
				}
				var gotErr error
				switch mode {
				case "Execute":
					_, gotErr = exec.Execute(context.Background(), auth, cliproxyexecutor.Request{Model: "gemini-4-argon", Payload: reqPayload}, opts)
				case "executeClaudeNonStream":
					_, gotErr = exec.executeClaudeNonStream(context.Background(), auth, cliproxyexecutor.Request{Model: "claude-sonnet-4-6", Payload: reqPayload}, opts)
				case "ExecuteStream":
					streamRes, errRun := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{Model: "gemini-4-argon", Payload: reqPayload}, opts)
					if errRun != nil {
						gotErr = errRun
					} else {
						for ch := range streamRes.Chunks {
							if ch.Err != nil {
								gotErr = ch.Err
							}
						}
					}
				}
				var sErr statusErr
				if !errors.As(gotErr, &sErr) || sErr.StatusCode() != http.StatusTooManyRequests {
					t.Fatalf("%s(grpc8) err = %#v, want HTTP 429 statusErr", mode, gotErr)
				}
				if len(*sleeps) != 0 {
					t.Fatalf("%s(grpc8) sleeps = %v, want 0 sleeps on QUOTA_EXHAUSTED", mode, *sleeps)
				}
			})
		}
	})

	t.Run("ExecuteStream does not publish attempt 1 headers on dropped thought frame before DECODE_PREEMPTED retry", func(t *testing.T) {
		sleeps := installFakeTPUSleeper(t, nil)
		var attempts atomic.Int32
		// A thought:true inlineData frame passes zeroOutputGuard.Observe as a
		// thought part (invoking emitTranslatedPayload), while the OpenAI stream
		// translator drops thought images and returns zero translated chunks.
		droppedThoughtFrame := `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"thought":true,"inlineData":{"mimeType":"image/png","data":"RFJBRlRfSU1BR0U="}}]}}],"modelVersion":"gemini-4-argon","responseId":"resp-dropped-thought"}}` + "\n\n"
		decodePreemptedFrame := `data: [{"error":{"code":14,"status":"UNAVAILABLE","message":"DECODE_PREEMPTED"}}]` + "\n\n"
		recoveredOpenAISSE := `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"recovered-after-dropped-thought"}]},"finishReason":"STOP"}],"modelVersion":"gemini-4-argon","responseId":"resp-ok","usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":3,"totalTokenCount":8}}}` + "\n\n"

		rt := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			_, _ = io.ReadAll(r.Body)
			if attempts.Add(1) == 1 {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "X-Request-Id": []string{"req-1"}},
					Body:       io.NopCloser(strings.NewReader(droppedThoughtFrame + decodePreemptedFrame)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "X-Request-Id": []string{"req-2"}},
				Body:       io.NopCloser(strings.NewReader(recoveredOpenAISSE)),
			}, nil
		})

		exec := NewAntigravityExecutor(&config.Config{})
		auth := newIssue7882Auth("tpu-dropped-thought-headers", "https://example.invalid")
		t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", rt)

		streamRes, errStream := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{
			Model:   "gemini-4-argon",
			Payload: []byte(`{"model":"gemini-4-argon","messages":[{"role":"user","content":"hi"}],"stream":true}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatOpenAI,
			ResponseFormat: sdktranslator.FormatOpenAI,
			Stream:         true,
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream() err = %v", errStream)
		}
		if gotID := streamRes.Headers.Get("X-Request-Id"); gotID != "req-2" {
			t.Fatalf("StreamResult.Headers[X-Request-Id] = %q, want req-2 (attempt 1 dropped frame must not publish req-1)", gotID)
		}
		var out strings.Builder
		for ch := range streamRes.Chunks {
			if ch.Err != nil {
				t.Fatalf("unexpected stream chunk err = %v", ch.Err)
			}
			out.Write(ch.Payload)
		}
		if !strings.Contains(out.String(), "recovered-after-dropped-thought") {
			t.Fatalf("stream output = %q, want recovered-after-dropped-thought", out.String())
		}
		if attempts.Load() != 2 || !reflect.DeepEqual(*sleeps, []time.Duration{100 * time.Millisecond}) {
			t.Fatalf("attempts=%d sleeps=%v, want 2 attempts and [100ms] sleep", attempts.Load(), *sleeps)
		}
	})
}
