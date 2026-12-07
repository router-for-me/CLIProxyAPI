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
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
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

func TestAntigravityHub2360RetryRulesAnd240sCeiling(t *testing.T) {
	reqPayload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
	okUnaryBody := `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"recovered-2360"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1,"totalTokenCount":2}}}`
	okSSEBody := "data: " + okUnaryBody + "\n\n"

	t.Run("TPU marker 15 retries same-auth pre-first-byte across Execute, executeClaudeNonStream, and ExecuteStream", func(t *testing.T) {
		const marker15 = "model unreachable due to incomplete envelope: unexpected EOF"
		for _, mode := range []string{"Execute", "executeClaudeNonStream", "ExecuteStream"} {
			t.Run(mode, func(t *testing.T) {
				sleeps := installFakeTPUSleeper(t, nil)
				var attempts atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.ReadAll(r.Body)
					n := attempts.Add(1)
					if n == 1 {
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusServiceUnavailable)
						_, _ = fmt.Fprintf(w, `{"error":{"code":503,"status":"UNAVAILABLE","message":%q}}`, marker15)
						return
					}
					if mode == "Execute" {
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusOK)
						_, _ = w.Write([]byte(okUnaryBody))
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(okSSEBody))
				}))
				defer server.Close()

				exec := NewAntigravityExecutor(&config.Config{})
				auth := newIssue7882Auth("tpu15-"+mode, server.URL)
				t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

				opts := cliproxyexecutor.Options{
					SourceFormat:   sdktranslator.FormatAntigravity,
					ResponseFormat: sdktranslator.FormatAntigravity,
					Stream:         mode == "ExecuteStream",
				}
				switch mode {
				case "Execute":
					resp, errExec := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{Model: "gemini-4-argon", Payload: reqPayload}, opts)
					if errExec != nil || !strings.Contains(string(resp.Payload), "recovered-2360") {
						t.Fatalf("Execute() = (%q, %v), want recovered-2360", string(resp.Payload), errExec)
					}
				case "executeClaudeNonStream":
					resp, errExec := exec.executeClaudeNonStream(context.Background(), auth, cliproxyexecutor.Request{Model: "claude-sonnet-4-6", Payload: reqPayload}, opts)
					if errExec != nil || !strings.Contains(string(resp.Payload), "recovered-2360") {
						t.Fatalf("executeClaudeNonStream() = (%q, %v), want recovered-2360", string(resp.Payload), errExec)
					}
				case "ExecuteStream":
					streamRes, errStream := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{Model: "gemini-4-argon", Payload: reqPayload}, opts)
					if errStream != nil {
						t.Fatalf("ExecuteStream() err = %v", errStream)
					}
					var out strings.Builder
					for ch := range streamRes.Chunks {
						if ch.Err != nil {
							t.Fatalf("stream chunk err = %v", ch.Err)
						}
						out.Write(ch.Payload)
					}
					if !strings.Contains(out.String(), "recovered-2360") {
						t.Fatalf("stream out = %q, want recovered-2360", out.String())
					}
				}
				if attempts.Load() != 2 || !reflect.DeepEqual(*sleeps, []time.Duration{100 * time.Millisecond}) {
					t.Fatalf("%s attempts=%d sleeps=%v, want 2 attempts and [100ms]", mode, attempts.Load(), *sleeps)
				}
			})
		}
	})

	t.Run("all 6 plain-text HTTP 502 substrings retry same-auth pre-first-byte", func(t *testing.T) {
		bodies502 := []string{
			"<html><title>502 Bad Gateway</title></html>",
			"502: Bad Gateway",
			"HTTP 502 error from edge",
			"upstream returned status 502",
			"failed (code 502)",
			"gateway code: 502",
		}
		for idx, body502 := range bodies502 {
			t.Run(fmt.Sprintf("502_%d", idx), func(t *testing.T) {
				sleeps := installFakeTPUSleeper(t, nil)
				var attempts atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.ReadAll(r.Body)
					if attempts.Add(1) == 1 {
						w.Header().Set("Content-Type", "text/plain")
						w.WriteHeader(http.StatusBadGateway)
						_, _ = w.Write([]byte(body502))
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(okUnaryBody))
				}))
				defer server.Close()

				exec := NewAntigravityExecutor(&config.Config{})
				auth := newIssue7882Auth(fmt.Sprintf("plain502-%d", idx), server.URL)
				t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

				resp, errExec := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
					Model:   "gemini-4-argon",
					Payload: reqPayload,
				}, cliproxyexecutor.Options{
					SourceFormat:   sdktranslator.FormatAntigravity,
					ResponseFormat: sdktranslator.FormatAntigravity,
				})
				if errExec != nil || !strings.Contains(string(resp.Payload), "recovered-2360") {
					t.Fatalf("Execute(502 %q) = (%q, %v), want recovered-2360", body502, string(resp.Payload), errExec)
				}
				if attempts.Load() != 2 || !reflect.DeepEqual(*sleeps, []time.Duration{100 * time.Millisecond}) {
					t.Fatalf("502 %q attempts=%d sleeps=%v, want 2 attempts and [100ms]", body502, attempts.Load(), *sleeps)
				}
			})
		}
	})

	t.Run("HTTP 400 incomplete envelope unexpected EOF retries same-auth while unrelated 400 does not", func(t *testing.T) {
		t.Run("retryable_400_incomplete_envelope", func(t *testing.T) {
			sleeps := installFakeTPUSleeper(t, nil)
			var attempts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.ReadAll(r.Body)
				if attempts.Add(1) == 1 {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"incomplete envelope: unexpected EOF"}}`))
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(okSSEBody))
			}))
			defer server.Close()

			exec := NewAntigravityExecutor(&config.Config{})
			auth := newIssue7882Auth("http400-eof-retry", server.URL)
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
				t.Fatalf("ExecuteStream(400 incomplete envelope) err = %v", errStream)
			}
			var out strings.Builder
			for ch := range streamRes.Chunks {
				if ch.Err != nil {
					t.Fatalf("chunk err = %v", ch.Err)
				}
				out.Write(ch.Payload)
			}
			if !strings.Contains(out.String(), "recovered-2360") {
				t.Fatalf("stream out = %q, want recovered-2360", out.String())
			}
			if attempts.Load() != 2 || !reflect.DeepEqual(*sleeps, []time.Duration{100 * time.Millisecond}) {
				t.Fatalf("attempts=%d sleeps=%v, want 2 attempts and [100ms]", attempts.Load(), *sleeps)
			}
		})

		t.Run("unrelated_400_business_error_never_retries", func(t *testing.T) {
			sleeps := installFakeTPUSleeper(t, nil)
			var attempts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.ReadAll(r.Body)
				attempts.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"Invalid JSON schema"}}`))
			}))
			defer server.Close()

			exec := NewAntigravityExecutor(&config.Config{})
			auth := newIssue7882Auth("http400-schema-noretry", server.URL)
			t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

			_, errExec := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
				Model:   "gemini-4-argon",
				Payload: reqPayload,
			}, cliproxyexecutor.Options{
				SourceFormat:   sdktranslator.FormatAntigravity,
				ResponseFormat: sdktranslator.FormatAntigravity,
			})
			var sErr statusErr
			if !errors.As(errExec, &sErr) || sErr.StatusCode() != http.StatusBadRequest {
				t.Fatalf("Execute(unrelated 400) err = %#v, want 400 statusErr", errExec)
			}
			if attempts.Load() != 1 || len(*sleeps) != 0 {
				t.Fatalf("unrelated 400 attempts=%d sleeps=%v, want 1 attempt and 0 sleeps", attempts.Load(), *sleeps)
			}
		})
	})

	t.Run("retryDelay exceeding 240s ceiling refuses same-auth retry across RetryInfo, quotaResetDelay, Retry-After, and error.message", func(t *testing.T) {
		ceilingCases := []struct {
			name    string
			status  int
			headers http.Header
			body    string
		}{
			{
				name:   "tpu_503_with_RetryInfo_241s",
				status: http.StatusServiceUnavailable,
				body:   `{"error":{"code":503,"status":"UNAVAILABLE","message":"PREFILL_QUEUE_OVERLOADED","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"241s"}]}}`,
			},
			{
				name:   "tpu_503_with_quotaResetDelay_250s",
				status: http.StatusServiceUnavailable,
				body:   `{"error":{"code":503,"status":"UNAVAILABLE","message":"DECODE_PREEMPTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"MODEL_CAPACITY_EXHAUSTED","metadata":{"quotaResetDelay":"250s"}}]}}`,
			},
			{
				name:    "plaintext_502_with_Retry_After_241",
				status:  http.StatusBadGateway,
				headers: http.Header{"Retry-After": []string{"241"}},
				body:    "502 Bad Gateway",
			},
			{
				name:   "http_400_incomplete_envelope_with_message_delay_5m",
				status: http.StatusBadRequest,
				body:   `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"incomplete envelope: unexpected EOF; retry in 5m"}}`,
			},
		}
		exec := NewAntigravityExecutor(&config.Config{})
		for _, tc := range ceilingCases {
			t.Run(tc.name, func(t *testing.T) {
				sleeps := installFakeTPUSleeper(t, nil)
				var attempts atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.ReadAll(r.Body)
					attempts.Add(1)
					for k, vals := range tc.headers {
						for _, v := range vals {
							w.Header().Add(k, v)
						}
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.body))
				}))
				defer server.Close()

				auth := newIssue7882Auth("ceiling-"+tc.name, server.URL)
				t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

				_, errExec := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
					Model:   "gemini-4-argon",
					Payload: reqPayload,
				}, cliproxyexecutor.Options{
					SourceFormat:   sdktranslator.FormatAntigravity,
					ResponseFormat: sdktranslator.FormatAntigravity,
				})
				if errExec == nil {
					t.Fatalf("%s: Execute() err = nil, want upstream status %d", tc.name, tc.status)
				}
				if attempts.Load() != 1 || len(*sleeps) != 0 {
					t.Fatalf("%s: attempts=%d sleeps=%v, want 1 attempt and 0 sleeps when retryDelay > 240s", tc.name, attempts.Load(), *sleeps)
				}
			})
		}

		// Boundary check: exactly 240s is within the inclusive ceiling and still allows TPU retry.
		if retryable, _ := exec.shouldAntigravitySameAuthMicroRetry(
			context.Background(),
			newIssue7882Auth("ceiling-boundary-240", "https://example.invalid"),
			http.StatusBadGateway,
			http.Header{"Retry-After": []string{"240"}},
			[]byte("502 Bad Gateway"),
		); !retryable {
			t.Fatal("shouldAntigravitySameAuthMicroRetry(502 with Retry-After=240s) = false, want true")
		}
	})
}

func TestAntigravityHub2360ReviewRemediationRetriesAndReadErrors(t *testing.T) {
	reqPayload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
	okUnaryBody := `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"ok-after-daily-502"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1,"totalTokenCount":2}}}`

	t.Run("Finding 2: response.error retryDelay=300s and body 0s + Retry-After=300 both veto same-auth retry", func(t *testing.T) {
		exec := NewAntigravityExecutor(&config.Config{})
		auth := newIssue7882Auth("cap240-multi", "https://example.invalid")

		respErrBody := []byte(`{"response":{"error":{"code":503,"status":"UNAVAILABLE","message":"DECODE_PREEMPTED","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"300s"}]}}}`)
		if retryable, _ := exec.shouldAntigravitySameAuthMicroRetry(context.Background(), auth, http.StatusServiceUnavailable, nil, respErrBody); retryable {
			t.Fatal("shouldAntigravitySameAuthMicroRetry(response.error retryDelay=300s) = true, want false")
		}
		if retryable, _ := exec.shouldAntigravityContinuationLegRetry(context.Background(), auth, http.StatusServiceUnavailable, nil, respErrBody); retryable {
			t.Fatal("shouldAntigravityContinuationLegRetry(response.error retryDelay=300s) = true, want false")
		}

		zeroBody := []byte(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"DECODE_PREEMPTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"MODEL_CAPACITY_EXHAUSTED"},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"0s"}]}}`)
		hdr300 := http.Header{"Retry-After": []string{"300"}}
		if retryable, _ := exec.shouldAntigravitySameAuthMicroRetry(context.Background(), auth, http.StatusTooManyRequests, hdr300, zeroBody); retryable {
			t.Fatal("shouldAntigravitySameAuthMicroRetry(body 0s + Retry-After 300s) = true, want false")
		}
		if retryable, _ := exec.shouldAntigravityContinuationLegRetry(context.Background(), auth, http.StatusTooManyRequests, hdr300, zeroBody); retryable {
			t.Fatal("shouldAntigravityContinuationLegRetry(body 0s + Retry-After 300s) = true, want false")
		}
		dec := decideAntigravity429WithHeaders(zeroBody, hdr300)
		if dec.kind == antigravity429DecisionInstantRetrySameAuth {
			t.Fatalf("decideAntigravity429WithHeaders(body 0s + Retry-After 300s).kind = %q, must never be InstantRetrySameAuth", dec.kind)
		}
	})

	t.Run("Finding 3: read errors preserve HTTP 402 billing semantics and respect Retry-After > 240s across all entrypoints", func(t *testing.T) {
		modes := []string{"Execute", "executeClaudeNonStream", "ExecuteStream"}

		for _, mode := range modes {
			t.Run(mode+"/402_with_TPU_read_error_never_retries_and_preserves_402", func(t *testing.T) {
				resetAntigravityCreditsRetryState()
				t.Cleanup(resetAntigravityCreditsRetryState)
				sleeps := installFakeTPUSleeper(t, nil)
				var attempts atomic.Int32
				rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					if req.URL.Path == "/v1internal:loadCodeAssist" {
						return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader("{}"))}, nil
					}
					attempts.Add(1)
					return &http.Response{
						StatusCode: http.StatusPaymentRequired,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       &failingBodyReadCloser{err: errors.New("PREFILL_QUEUE_OVERLOADED during body read")},
					}, nil
				})
				exec := NewAntigravityExecutor(newIssue7882PooledConfig("", true))
				auth := newIssue7882Auth("readerr-402-tpu-"+mode, "https://ag-readerr.test")
				t.Cleanup(func() {
					closeAntigravityAuthIdleTransports(auth)
					cliproxyauth.SetAntigravityCreditsHint(auth.ID, cliproxyauth.AntigravityCreditsHint{})
				})
				ctx := cliproxyauth.WithAntigravityCredits(context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt)))
				opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, ResponseFormat: sdktranslator.FormatAntigravity, Stream: mode == "ExecuteStream"}
				var gotErr error
				switch mode {
				case "Execute":
					_, gotErr = exec.Execute(ctx, auth, cliproxyexecutor.Request{Model: "gemini-4-argon", Payload: reqPayload}, opts)
				case "executeClaudeNonStream":
					_, gotErr = exec.executeClaudeNonStream(ctx, auth, cliproxyexecutor.Request{Model: "claude-sonnet-4-6", Payload: reqPayload}, opts)
				case "ExecuteStream":
					res, errStream := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{Model: "gemini-4-argon", Payload: reqPayload}, opts)
					if errStream != nil {
						gotErr = errStream
					} else if res != nil {
						for ch := range res.Chunks {
							if ch.Err != nil {
								gotErr = ch.Err
							}
						}
					}
				}
				var sErr statusErr
				if !errors.As(gotErr, &sErr) || sErr.StatusCode() != http.StatusPaymentRequired || !sErr.IsCredentialScoped() {
					t.Fatalf("%s 402+TPU read err = %#v, want 402 credentialScoped=true", mode, gotErr)
				}
				if attempts.Load() != 1 || len(*sleeps) != 0 {
					t.Fatalf("%s 402+TPU read attempts=%d sleeps=%v, want 1 attempt and 0 sleeps", mode, attempts.Load(), *sleeps)
				}
				if _, disabled := antigravityCreditsFailureByAuth.Load(antigravityCreditsTestCacheKey(auth)); !disabled {
					t.Fatalf("%s 402+TPU read error did not permanently disable credits", mode)
				}
			})

			t.Run(mode+"/402_with_non_TPU_read_error_preserves_402_and_disables_credits", func(t *testing.T) {
				resetAntigravityCreditsRetryState()
				t.Cleanup(resetAntigravityCreditsRetryState)
				sleeps := installFakeTPUSleeper(t, nil)
				var attempts atomic.Int32
				rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					if req.URL.Path == "/v1internal:loadCodeAssist" {
						return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader("{}"))}, nil
					}
					attempts.Add(1)
					return &http.Response{
						StatusCode: http.StatusPaymentRequired,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       &failingBodyReadCloser{err: io.ErrUnexpectedEOF},
					}, nil
				})
				exec := NewAntigravityExecutor(newIssue7882PooledConfig("", true))
				auth := newIssue7882Auth("readerr-402-eof-"+mode, "https://ag-readerr.test")
				t.Cleanup(func() {
					closeAntigravityAuthIdleTransports(auth)
					cliproxyauth.SetAntigravityCreditsHint(auth.ID, cliproxyauth.AntigravityCreditsHint{})
				})
				ctx := cliproxyauth.WithAntigravityCredits(context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt)))
				opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, ResponseFormat: sdktranslator.FormatAntigravity, Stream: mode == "ExecuteStream"}
				var gotErr error
				switch mode {
				case "Execute":
					_, gotErr = exec.Execute(ctx, auth, cliproxyexecutor.Request{Model: "gemini-4-argon", Payload: reqPayload}, opts)
				case "executeClaudeNonStream":
					_, gotErr = exec.executeClaudeNonStream(ctx, auth, cliproxyexecutor.Request{Model: "claude-sonnet-4-6", Payload: reqPayload}, opts)
				case "ExecuteStream":
					res, errStream := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{Model: "gemini-4-argon", Payload: reqPayload}, opts)
					if errStream != nil {
						gotErr = errStream
					} else if res != nil {
						for ch := range res.Chunks {
							if ch.Err != nil {
								gotErr = ch.Err
							}
						}
					}
				}
				var sErr statusErr
				if !errors.As(gotErr, &sErr) || sErr.StatusCode() != http.StatusPaymentRequired || !sErr.IsCredentialScoped() {
					t.Fatalf("%s 402+EOF read err = %#v, want 402 credentialScoped=true", mode, gotErr)
				}
				if attempts.Load() != 1 || len(*sleeps) != 0 {
					t.Fatalf("%s 402+EOF read attempts=%d sleeps=%v, want 1 attempt and 0 sleeps", mode, attempts.Load(), *sleeps)
				}
				if _, disabled := antigravityCreditsFailureByAuth.Load(antigravityCreditsTestCacheKey(auth)); !disabled {
					t.Fatalf("%s 402+EOF read error did not permanently disable credits", mode)
				}
			})

			t.Run(mode+"/503_with_Retry_After_300_and_TPU_read_error_refuses_retry", func(t *testing.T) {
				sleeps := installFakeTPUSleeper(t, nil)
				var attempts atomic.Int32
				rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					attempts.Add(1)
					return &http.Response{
						StatusCode: http.StatusServiceUnavailable,
						Header:     http.Header{"Content-Type": []string{"application/json"}, "Retry-After": []string{"300"}},
						Body:       &failingBodyReadCloser{err: errors.New("PREFILL_QUEUE_OVERLOADED during body read")},
					}, nil
				})
				exec := NewAntigravityExecutor(&config.Config{})
				auth := newIssue7882Auth("readerr-503-cap-"+mode, "https://ag-readerr.test")
				t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })
				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
				opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, ResponseFormat: sdktranslator.FormatAntigravity, Stream: mode == "ExecuteStream"}
				switch mode {
				case "Execute":
					_, _ = exec.Execute(ctx, auth, cliproxyexecutor.Request{Model: "gemini-4-argon", Payload: reqPayload}, opts)
				case "executeClaudeNonStream":
					_, _ = exec.executeClaudeNonStream(ctx, auth, cliproxyexecutor.Request{Model: "claude-sonnet-4-6", Payload: reqPayload}, opts)
				case "ExecuteStream":
					res, _ := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{Model: "gemini-4-argon", Payload: reqPayload}, opts)
					if res != nil {
						for range res.Chunks {
						}
					}
				}
				if attempts.Load() != 1 || len(*sleeps) != 0 {
					t.Fatalf("%s 503+Retry-After:300+TPU read attempts=%d sleeps=%v, want 1 attempt and 0 sleeps", mode, attempts.Load(), *sleeps)
				}
			})
		}
	})

	t.Run("Finding 6: HTTP 503 with daily-cloudcode-pa.googleapis.com plain-text 502 body IS retryable", func(t *testing.T) {
		sleeps := installFakeTPUSleeper(t, nil)
		var attempts atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			if attempts.Add(1) == 1 {
				w.Header().Set("Content-Type", "text/plain")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte("HTTP 502 from daily-cloudcode-pa.googleapis.com"))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(okUnaryBody))
		}))
		defer server.Close()

		exec := NewAntigravityExecutor(&config.Config{})
		auth := newIssue7882Auth("daily-502-retry", server.URL)
		t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

		resp, errExec := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "gemini-4-argon",
			Payload: reqPayload,
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatAntigravity,
		})
		if errExec != nil || !strings.Contains(string(resp.Payload), "ok-after-daily-502") {
			t.Fatalf("Execute(503 daily-cloudcode-pa) = (%q, %v), want retry recovery", string(resp.Payload), errExec)
		}
		if attempts.Load() != 2 || len(*sleeps) != 1 {
			t.Fatalf("attempts=%d sleeps=%v, want 2 attempts and 1 sleep", attempts.Load(), *sleeps)
		}
	})
}

type countingRefreshAntigravityExecutor struct {
	*AntigravityExecutor
	refreshCalls atomic.Int32
	refreshFn    func(ctx context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error)
}

func (e *countingRefreshAntigravityExecutor) Refresh(ctx context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	e.refreshCalls.Add(1)
	if e.refreshFn != nil {
		return e.refreshFn(ctx, auth)
	}
	return e.AntigravityExecutor.Refresh(ctx, auth)
}

func TestAntigravityHub2360Round2Findings(t *testing.T) {
	reqPayload := []byte(`{"project":"test-project","model":"gemini-4-argon","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
	okUnaryBody := `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"ok-round2"}]},"finishReason":"STOP"}]}}`

	t.Run("Fix 1: statusErr/decide429 propagate >240s max delay and Manager refuses same-credential retry while allowing failover", func(t *testing.T) {
		// Unit check on newAntigravityStatusErrWithHeaders & decideAntigravity429WithHeaders.
		zeroBody := []byte(`{"error":{"code":503,"status":"UNAVAILABLE","message":"DECODE_PREEMPTED","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"0s"}]}}`)
		hdr300 := http.Header{"Retry-After": []string{"300"}}
		sErr503 := newAntigravityStatusErrWithHeaders(http.StatusServiceUnavailable, hdr300, zeroBody)
		if sErr503.RetryAfter() == nil || *sErr503.RetryAfter() != 300*time.Second {
			t.Fatalf("newAntigravityStatusErrWithHeaders(503, 0s + Retry-After 300) retryAfter = %v, want 300s", sErr503.RetryAfter())
		}
		zero429Body := []byte(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"DECODE_PREEMPTED","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"0s"}]}}`)
		dec429 := decideAntigravity429WithHeaders(zero429Body, hdr300)
		if dec429.retryAfter == nil || *dec429.retryAfter != 300*time.Second {
			t.Fatalf("decideAntigravity429WithHeaders(429, 0s + Retry-After 300) retryAfter = %v, want 300s", dec429.retryAfter)
		}
		sErr500 := newAntigravityStatusErrWithHeaders(http.StatusInternalServerError, hdr300, []byte(`{"error":{"code":500,"message":"internal"}}`))
		if sErr500.RetryAfter() == nil || *sErr500.RetryAfter() != 300*time.Second {
			t.Fatalf("newAntigravityStatusErrWithHeaders(500, Retry-After 300) retryAfter = %v, want 300s", sErr500.RetryAfter())
		}

		// Single-credential real Manager.Execute with DisableCooling=true and RequestRetry=2
		// must execute strictly once and never retry same credential across rounds.
		t.Run("single_credential_DisableCooling_RequestRetry2_refuses_retry", func(t *testing.T) {
			sleeps := installFakeTPUSleeper(t, nil)
			const model = "gemini-4-argon-round2-single-cap"
			var upstreamCalls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.ReadAll(r.Body)
				upstreamCalls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Retry-After", "300")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write(zeroBody)
			}))
			defer srv.Close()

			cfg := &config.Config{DisableCooling: true}
			exec := NewAntigravityExecutor(cfg)
			manager := cliproxyauth.NewManager(nil, &cliproxyauth.FillFirstSelector{}, nil)
			manager.SetConfig(cfg)
			manager.SetRetryConfig(2, 0, 600)
			manager.RegisterExecutor(exec)

			authID := "ag-r2-cap-single"
			auth := newIssue7882Auth(authID, srv.URL)
			registry.GetGlobalRegistry().RegisterClient(authID, "antigravity", []*registry.ModelInfo{{ID: model}})
			t.Cleanup(func() {
				registry.GetGlobalRegistry().UnregisterClient(authID)
				closeAntigravityAuthIdleTransports(auth)
			})
			if _, errReg := manager.Register(context.Background(), auth); errReg != nil {
				t.Fatalf("Register error = %v", errReg)
			}

			_, errExec := manager.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
				Model:   model,
				Payload: reqPayload,
			}, cliproxyexecutor.Options{
				SourceFormat:   sdktranslator.FormatAntigravity,
				ResponseFormat: sdktranslator.FormatAntigravity,
			})
			if errExec == nil {
				t.Fatal("Execute() = nil, want 503 error")
			}
			if upstreamCalls.Load() != 1 || len(*sleeps) != 0 {
				t.Fatalf("single cred >240s cap: upstreamCalls=%d sleeps=%v, want 1 call and 0 sleeps", upstreamCalls.Load(), *sleeps)
			}
		})

		// Two-credential real Manager.Execute with DisableCooling=true and RequestRetry=2:
		// authA returns 503 + RetryInfo 0s + Retry-After 300 -> fails over to healthy authB and succeeds.
		t.Run("two_credentials_failover_to_healthy_sibling_succeeds", func(t *testing.T) {
			sleeps := installFakeTPUSleeper(t, nil)
			const model = "gemini-4-argon-round2-failover-cap"
			var callsA, callsB atomic.Int32
			srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.ReadAll(r.Body)
				callsA.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Retry-After", "300")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write(zeroBody)
			}))
			defer srvA.Close()
			srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.ReadAll(r.Body)
				callsB.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(okUnaryBody))
			}))
			defer srvB.Close()

			cfg := &config.Config{DisableCooling: true}
			exec := NewAntigravityExecutor(cfg)
			manager := cliproxyauth.NewManager(nil, &cliproxyauth.FillFirstSelector{}, nil)
			manager.SetConfig(cfg)
			manager.SetRetryConfig(2, 0, 600)
			manager.RegisterExecutor(exec)

			authA := newIssue7882Auth("ag-r2-cap-a", srvA.URL)
			authB := newIssue7882Auth("ag-r2-cap-b", srvB.URL)
			for _, a := range []*cliproxyauth.Auth{authA, authB} {
				registry.GetGlobalRegistry().RegisterClient(a.ID, "antigravity", []*registry.ModelInfo{{ID: model}})
				id := a.ID
				authRef := a
				t.Cleanup(func() {
					registry.GetGlobalRegistry().UnregisterClient(id)
					closeAntigravityAuthIdleTransports(authRef)
				})
				if _, errReg := manager.Register(context.Background(), a); errReg != nil {
					t.Fatalf("Register(%s) error = %v", id, errReg)
				}
			}

			resp, errExec := manager.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
				Model:   model,
				Payload: reqPayload,
			}, cliproxyexecutor.Options{
				SourceFormat:   sdktranslator.FormatAntigravity,
				ResponseFormat: sdktranslator.FormatAntigravity,
			})
			if errExec != nil || !strings.Contains(string(resp.Payload), "ok-round2") {
				t.Fatalf("Execute() = (%q, %v), want ok-round2 via authB", string(resp.Payload), errExec)
			}
			if callsA.Load() != 1 || callsB.Load() != 1 || len(*sleeps) != 0 {
				t.Fatalf("callsA=%d callsB=%d sleeps=%v, want 1, 1, 0", callsA.Load(), callsB.Load(), *sleeps)
			}
		})
	})

	t.Run("Fix 2: truncated 503 JSON with retryDelay >240s or truncated key refuses retry across Execute, executeClaudeNonStream, ExecuteStream", func(t *testing.T) {
		partialCases := []struct {
			name   string
			prefix string
		}{
			{
				name:   "partial_retryDelay_300s",
				prefix: `{"error":{"code":503,"details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"300s"}`,
			},
			{
				name:   "truncated_retryDelay_value",
				prefix: `{"error":{"code":503,"details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"999`,
			},
		}
		for _, pc := range partialCases {
			for _, mode := range []string{"Execute", "executeClaudeNonStream", "ExecuteStream"} {
				t.Run(pc.name+"/"+mode, func(t *testing.T) {
					sleeps := installFakeTPUSleeper(t, nil)
					var attempts atomic.Int32
					rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
						attempts.Add(1)
						return &http.Response{
							StatusCode: http.StatusServiceUnavailable,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body: &failingBodyReadCloser{
								prefix: []byte(pc.prefix),
								err:    io.ErrUnexpectedEOF,
							},
						}, nil
					})
					exec := NewAntigravityExecutor(&config.Config{})
					auth := newIssue7882Auth("readerr-partial-"+pc.name+"-"+mode, "https://ag-partial.test")
					t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })
					ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
					opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, ResponseFormat: sdktranslator.FormatAntigravity, Stream: mode == "ExecuteStream"}
					var gotErr error
					switch mode {
					case "Execute":
						_, gotErr = exec.Execute(ctx, auth, cliproxyexecutor.Request{Model: "gemini-4-argon", Payload: reqPayload}, opts)
					case "executeClaudeNonStream":
						_, gotErr = exec.executeClaudeNonStream(ctx, auth, cliproxyexecutor.Request{Model: "claude-sonnet-4-6", Payload: reqPayload}, opts)
					case "ExecuteStream":
						res, errStream := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{Model: "gemini-4-argon", Payload: reqPayload}, opts)
						if errStream != nil {
							gotErr = errStream
						} else if res != nil {
							for ch := range res.Chunks {
								if ch.Err != nil {
									gotErr = ch.Err
								}
							}
						}
					}
					if attempts.Load() != 1 || len(*sleeps) != 0 {
						t.Fatalf("%s/%s attempts=%d sleeps=%v, want 1 attempt and 0 sleeps", pc.name, mode, attempts.Load(), *sleeps)
					}
					var sErr statusErr
					if !errors.As(gotErr, &sErr) || sErr.StatusCode() != http.StatusServiceUnavailable {
						t.Fatalf("%s/%s err = %#v, want statusErr 503", pc.name, mode, gotErr)
					}
					if sErr.RetryAfter() == nil || *sErr.RetryAfter() <= helps.AntigravityRetryDelayCeiling {
						t.Fatalf("%s/%s retryAfter = %v, want >240s to propagate ceiling veto to Manager", pc.name, mode, sErr.RetryAfter())
					}
				})
			}
		}
	})

	t.Run("Fix 3: terminal 401 BILLING_DISABLED skips sync/verify/bg refresh and leaves RejectedAccessToken empty while ACCESS_TOKEN_EXPIRED keeps 1x refresh", func(t *testing.T) {
		billingDisabled401 := `{"error":{"code":401,"status":"UNAUTHENTICATED","message":"Billing disabled","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"BILLING_DISABLED"}]}}`
		tokenExpired401 := `{"error":{"code":401,"status":"UNAUTHENTICATED","message":"Request had invalid authentication credentials.","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_EXPIRED"}]}}`

		t.Run("Manager_Execute_401_BILLING_DISABLED_no_refresh_no_rejected_token_failover_succeeds", func(t *testing.T) {
			const model = "gemini-4-argon-round2-401-billing"
			var callsA, callsB atomic.Int32
			srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.ReadAll(r.Body)
				callsA.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(billingDisabled401))
			}))
			defer srvA.Close()
			srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.ReadAll(r.Body)
				callsB.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(okUnaryBody))
			}))
			defer srvB.Close()

			cfg := &config.Config{}
			countedExec := &countingRefreshAntigravityExecutor{AntigravityExecutor: NewAntigravityExecutor(cfg)}
			manager := cliproxyauth.NewManager(nil, &cliproxyauth.FillFirstSelector{}, nil)
			manager.SetConfig(cfg)
			manager.RegisterExecutor(countedExec)

			authA := newIssue7882Auth("ag-r2-401-billing-a", srvA.URL)
			authA.Metadata["refresh_token"] = "rt-billing-a"
			authA.Metadata["access_token"] = "at-billing-a"
			authB := newIssue7882Auth("ag-r2-401-billing-b", srvB.URL)
			for _, a := range []*cliproxyauth.Auth{authA, authB} {
				registry.GetGlobalRegistry().RegisterClient(a.ID, "antigravity", []*registry.ModelInfo{{ID: model}})
				id := a.ID
				authRef := a
				t.Cleanup(func() {
					registry.GetGlobalRegistry().UnregisterClient(id)
					closeAntigravityAuthIdleTransports(authRef)
				})
				if _, errReg := manager.Register(context.Background(), a); errReg != nil {
					t.Fatalf("Register(%s) error = %v", id, errReg)
				}
			}

			_, errExec := manager.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
				Model:   model,
				Payload: reqPayload,
			}, cliproxyexecutor.Options{
				SourceFormat:   sdktranslator.FormatAntigravity,
				ResponseFormat: sdktranslator.FormatAntigravity,
			})
			if errExec == nil || antigravityStatusCodeFromError(errExec) != http.StatusUnauthorized {
				t.Fatalf("Execute() error = %v, want HTTP 401 terminal stop without sibling failover", errExec)
			}
			if callsA.Load() != 1 || callsB.Load() != 0 {
				t.Fatalf("callsA=%d callsB=%d, want 1, 0", callsA.Load(), callsB.Load())
			}
			if countedExec.refreshCalls.Load() != 0 {
				t.Fatalf("refreshCalls = %d, want 0 for 401 BILLING_DISABLED", countedExec.refreshCalls.Load())
			}
			gotA, okA := manager.GetByID(authA.ID)
			if !okA || gotA == nil {
				t.Fatal("authA missing from manager")
			}
			if gotA.RejectedAccessToken != "" {
				t.Fatalf("authA.RejectedAccessToken = %q, want empty", gotA.RejectedAccessToken)
			}
			if !gotA.NextRefreshAfter.IsZero() {
				t.Fatalf("authA.NextRefreshAfter = %v, want zero (no background refresh scheduled)", gotA.NextRefreshAfter)
			}
			if !gotA.Unavailable {
				t.Fatal("authA.Unavailable = false, want true (cooled for failover)")
			}
			if gotA.LastError == nil || gotA.LastError.Code != cliproxyauth.ErrorCodeTerminalUnauthorized {
				t.Fatalf("authA.LastError = %+v, want Code=%q", gotA.LastError, cliproxyauth.ErrorCodeTerminalUnauthorized)
			}
		})

		t.Run("Manager_VerifyInference_401_BILLING_DISABLED_no_refresh_no_rejected_token", func(t *testing.T) {
			const model = "gemini-4-argon-round2-verify-401"
			var upstreamCalls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.ReadAll(r.Body)
				upstreamCalls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(billingDisabled401))
			}))
			defer srv.Close()

			cfg := &config.Config{}
			countedExec := &countingRefreshAntigravityExecutor{AntigravityExecutor: NewAntigravityExecutor(cfg)}
			manager := cliproxyauth.NewManager(nil, &cliproxyauth.FillFirstSelector{}, nil)
			manager.SetConfig(cfg)
			manager.RegisterExecutor(countedExec)

			auth := newIssue7882Auth("ag-r2-verify-401", srv.URL)
			auth.Metadata["refresh_token"] = "rt-verify-billing"
			auth.Metadata["access_token"] = "at-verify-billing"
			registry.GetGlobalRegistry().RegisterClient(auth.ID, "antigravity", []*registry.ModelInfo{{ID: model}})
			t.Cleanup(func() {
				registry.GetGlobalRegistry().UnregisterClient(auth.ID)
				closeAntigravityAuthIdleTransports(auth)
			})
			if _, errReg := manager.Register(context.Background(), auth); errReg != nil {
				t.Fatalf("Register error = %v", errReg)
			}

			_, errVerify := manager.VerifyInference(context.Background(), auth.ID, model)
			if errVerify == nil {
				t.Fatal("VerifyInference(401 BILLING_DISABLED) = nil, want error")
			}
			if upstreamCalls.Load() != 1 {
				t.Fatalf("VerifyInference upstreamCalls = %d, want 1", upstreamCalls.Load())
			}
			if countedExec.refreshCalls.Load() != 0 {
				t.Fatalf("VerifyInference refreshCalls = %d, want 0", countedExec.refreshCalls.Load())
			}
			gotAuth, ok := manager.GetByID(auth.ID)
			if !ok || gotAuth == nil {
				t.Fatal("auth missing after VerifyInference")
			}
			if gotAuth.RejectedAccessToken != "" {
				t.Fatalf("VerifyInference RejectedAccessToken = %q, want empty", gotAuth.RejectedAccessToken)
			}
			if !gotAuth.NextRefreshAfter.IsZero() {
				t.Fatalf("VerifyInference NextRefreshAfter = %v, want zero", gotAuth.NextRefreshAfter)
			}
		})

		t.Run("401_ACCESS_TOKEN_EXPIRED_keeps_1x_refresh_retry", func(t *testing.T) {
			sErr := newAntigravityStatusErrWithHeaders(http.StatusUnauthorized, nil, []byte(tokenExpired401))
			if sErr.IsTerminalUnauthorized() {
				t.Fatal("401 ACCESS_TOKEN_EXPIRED must NOT set terminalUnauthorized")
			}
			sErrBilling := newAntigravityStatusErrWithHeaders(http.StatusUnauthorized, nil, []byte(billingDisabled401))
			if !sErrBilling.IsTerminalUnauthorized() {
				t.Fatal("401 BILLING_DISABLED must set terminalUnauthorized=true")
			}
			if sErrBilling.IsUnauthorizedRefreshAttempted() {
				t.Fatal("401 BILLING_DISABLED must not reuse unauthorizedRefreshAttempted flag")
			}
		})
	})

	t.Run("Fix 6: CountTokens preserves HTTP 402 on body read error and permanently disables credits", func(t *testing.T) {
		t.Run("402_with_ErrUnexpectedEOF", func(t *testing.T) {
			var attempts atomic.Int32
			rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				attempts.Add(1)
				return &http.Response{
					StatusCode: http.StatusPaymentRequired,
					Header: http.Header{
						"Content-Type":                []string{"application/json"},
						"X-Goog-Sherlog-Link":         []string{"https://sherlog.corp.google.com/402"},
						"X-Cloudaicompanion-Trace-Id": []string{"trace-count-402"},
					},
					Body: &failingBodyReadCloser{err: io.ErrUnexpectedEOF},
				}, nil
			})
			exec := NewAntigravityExecutor(&config.Config{})
			auth := newIssue7882Auth("count-tokens-402-eof", "https://ag-count-402.test")
			t.Cleanup(func() {
				closeAntigravityAuthIdleTransports(auth)
				clearAntigravityCreditsPermanentlyDisabled(auth)
				cliproxyauth.SetAntigravityCreditsHint(auth.ID, cliproxyauth.AntigravityCreditsHint{})
			})
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
			_, gotErr := exec.CountTokens(ctx, auth, cliproxyexecutor.Request{
				Model:   "gemini-4-argon",
				Payload: reqPayload,
			}, cliproxyexecutor.Options{
				SourceFormat:   sdktranslator.FormatAntigravity,
				ResponseFormat: sdktranslator.FormatAntigravity,
			})
			var sErr statusErr
			if !errors.As(gotErr, &sErr) || sErr.StatusCode() != http.StatusPaymentRequired || !sErr.IsCredentialScoped() {
				t.Fatalf("CountTokens(402+EOF) err = %#v, want statusErr 402 credentialScoped=true", gotErr)
			}
			if attempts.Load() != 1 {
				t.Fatalf("CountTokens(402+EOF) attempts = %d, want 1", attempts.Load())
			}
			if _, disabled := antigravityCreditsFailureByAuth.Load(antigravityCreditsTestCacheKey(auth)); !disabled {
				t.Fatal("CountTokens(402+EOF) did not permanently disable credits")
			}
		})

		t.Run("402_with_complete_body_disables_credits", func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.ReadAll(r.Body)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusPaymentRequired)
				_, _ = w.Write([]byte(`{"error":{"code":402,"status":"FAILED_PRECONDITION","message":"Payment required"}}`))
			}))
			defer srv.Close()

			exec := NewAntigravityExecutor(&config.Config{})
			auth := newIssue7882Auth("count-tokens-402-full", srv.URL)
			t.Cleanup(func() {
				closeAntigravityAuthIdleTransports(auth)
				clearAntigravityCreditsPermanentlyDisabled(auth)
				cliproxyauth.SetAntigravityCreditsHint(auth.ID, cliproxyauth.AntigravityCreditsHint{})
			})
			_, gotErr := exec.CountTokens(context.Background(), auth, cliproxyexecutor.Request{
				Model:   "gemini-4-argon",
				Payload: reqPayload,
			}, cliproxyexecutor.Options{
				SourceFormat:   sdktranslator.FormatAntigravity,
				ResponseFormat: sdktranslator.FormatAntigravity,
			})
			var sErr statusErr
			if !errors.As(gotErr, &sErr) || sErr.StatusCode() != http.StatusPaymentRequired || !sErr.IsCredentialScoped() {
				t.Fatalf("CountTokens(402) err = %#v, want statusErr 402 credentialScoped=true", gotErr)
			}
			if _, disabled := antigravityCreditsFailureByAuth.Load(antigravityCreditsTestCacheKey(auth)); !disabled {
				t.Fatal("CountTokens(402) did not permanently disable credits")
			}
		})
	})
}

func TestAntigravityHub2360Round3Truncated401ReadError(t *testing.T) {
	reqPayload := []byte(`{"project":"test-project","model":"gemini-4-argon","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)

	t.Run("Manager.Execute 401 Retry-After 300 ErrUnexpectedEOF triggers 0 OAuth refreshes and 0 RejectedAccessToken", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			prefix []byte
		}{
			{
				name:   "partial_billing_disabled_401",
				prefix: []byte(`{"error":{"code":401,"status":"UNAUTHENTICATED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"BILLING_DISABLED"`),
			},
			{
				name:   "empty_body_401",
				prefix: nil,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				sleeps := installFakeTPUSleeper(t, nil)
				const model = "gemini-4-argon-round3-401-eof"
				var upstreamCalls atomic.Int32
				var oauthCalls atomic.Int32
				rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					if req.URL.String() == "https://oauth2.googleapis.com/token" {
						oauthCalls.Add(1)
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"access_token":"unexpected-refreshed","expires_in":3600}`)),
						}, nil
					}
					upstreamCalls.Add(1)
					return &http.Response{
						StatusCode: http.StatusUnauthorized,
						Header: http.Header{
							"Content-Type": []string{"application/json"},
							"Retry-After":  []string{"300"},
						},
						Body: &failingBodyReadCloser{
							prefix: tc.prefix,
							err:    io.ErrUnexpectedEOF,
						},
					}, nil
				})

				cfg := &config.Config{}
				countedExec := &countingRefreshAntigravityExecutor{AntigravityExecutor: NewAntigravityExecutor(cfg)}
				manager := cliproxyauth.NewManager(nil, &cliproxyauth.FillFirstSelector{}, nil)
				manager.SetConfig(cfg)
				manager.RegisterExecutor(countedExec)

				auth := newIssue7882Auth("ag-r3-401-eof-"+tc.name, "https://ag-r3-401-eof.test")
				auth.Metadata["refresh_token"] = "rt-r3-401-eof"
				auth.Metadata["access_token"] = "at-r3-401-eof"
				registry.GetGlobalRegistry().RegisterClient(auth.ID, "antigravity", []*registry.ModelInfo{{ID: model}})
				t.Cleanup(func() {
					registry.GetGlobalRegistry().UnregisterClient(auth.ID)
					closeAntigravityAuthIdleTransports(auth)
				})
				if _, errReg := manager.Register(context.Background(), auth); errReg != nil {
					t.Fatalf("Register error = %v", errReg)
				}

				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
				_, errExec := manager.Execute(ctx, []string{"antigravity"}, cliproxyexecutor.Request{
					Model:   model,
					Payload: reqPayload,
				}, cliproxyexecutor.Options{
					SourceFormat:   sdktranslator.FormatAntigravity,
					ResponseFormat: sdktranslator.FormatAntigravity,
				})
				if errExec == nil {
					t.Fatal("Manager.Execute(401 + Retry-After: 300 + ErrUnexpectedEOF) = nil, want 401 error")
				}
				var sErr statusErr
				if !errors.As(errExec, &sErr) || sErr.StatusCode() != http.StatusUnauthorized {
					t.Fatalf("errExec = %#v, want statusErr 401", errExec)
				}
				if !sErr.IsUnclassifiedUnauthorized() {
					t.Fatalf("sErr.IsUnclassifiedUnauthorized() = false, want true (sErr=%+v)", sErr)
				}
				if upstreamCalls.Load() != 1 || len(*sleeps) != 0 {
					t.Fatalf("upstreamCalls=%d sleeps=%v, want 1 and 0", upstreamCalls.Load(), *sleeps)
				}
				if countedExec.refreshCalls.Load() != 0 || oauthCalls.Load() != 0 {
					t.Fatalf("refreshCalls=%d oauthCalls=%d, want 0 and 0", countedExec.refreshCalls.Load(), oauthCalls.Load())
				}
				gotAuth, ok := manager.GetByID(auth.ID)
				if !ok || gotAuth == nil {
					t.Fatal("auth missing from manager")
				}
				if gotAuth.RejectedAccessToken != "" {
					t.Fatalf("RejectedAccessToken = %q, want empty", gotAuth.RejectedAccessToken)
				}
				if !gotAuth.NextRefreshAfter.IsZero() {
					t.Fatalf("NextRefreshAfter = %v, want zero (no background refresh scheduled)", gotAuth.NextRefreshAfter)
				}
			})
		}
	})

	t.Run("all 4 read-error blocked paths annotate 401 as unclassifiedUnauthorized", func(t *testing.T) {
		for _, mode := range []string{"Execute", "executeClaudeNonStream", "ExecuteStream", "ExecuteStreamReconnect"} {
			t.Run(mode, func(t *testing.T) {
				sleeps := installFakeTPUSleeper(t, nil)
				var calls atomic.Int32
				rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					n := calls.Add(1)
					if mode == "ExecuteStreamReconnect" && n == 1 {
						// First leg returns 200 SSE that fails pre-first-byte with a TPU error to trigger dialStreamLeg.
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
							Body:       &failingBodyReadCloser{err: errors.New("DECODE_PREEMPTED")},
						}, nil
					}
					return &http.Response{
						StatusCode: http.StatusUnauthorized,
						Header: http.Header{
							"Content-Type": []string{"application/json"},
							"Retry-After":  []string{"300"},
						},
						Body: &failingBodyReadCloser{
							prefix: []byte(`{"error":{"code":401,"message":"partial`),
							err:    io.ErrUnexpectedEOF,
						},
					}, nil
				})
				exec := NewAntigravityExecutor(&config.Config{})
				auth := newIssue7882Auth("ag-r3-readerr-401-"+mode, "https://ag-r3-readerr-401.test")
				t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })
				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
				opts := cliproxyexecutor.Options{
					SourceFormat:   sdktranslator.FormatAntigravity,
					ResponseFormat: sdktranslator.FormatAntigravity,
					Stream:         mode == "ExecuteStream" || mode == "ExecuteStreamReconnect",
				}
				var gotErr error
				switch mode {
				case "Execute":
					_, gotErr = exec.Execute(ctx, auth, cliproxyexecutor.Request{Model: "gemini-4-argon", Payload: reqPayload}, opts)
				case "executeClaudeNonStream":
					_, gotErr = exec.executeClaudeNonStream(ctx, auth, cliproxyexecutor.Request{Model: "claude-sonnet-4-6", Payload: reqPayload}, opts)
				case "ExecuteStream", "ExecuteStreamReconnect":
					res, errStream := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{Model: "gemini-4-argon", Payload: reqPayload}, opts)
					if errStream != nil {
						gotErr = errStream
					} else if res != nil {
						for ch := range res.Chunks {
							if ch.Err != nil {
								gotErr = ch.Err
							}
						}
					}
				}
				var sErr statusErr
				if !errors.As(gotErr, &sErr) || sErr.StatusCode() != http.StatusUnauthorized || !sErr.IsUnclassifiedUnauthorized() {
					t.Fatalf("%s err = %#v, want statusErr 401 with unclassifiedUnauthorized=true", mode, gotErr)
				}
				wantCalls := int32(1)
				if mode == "ExecuteStreamReconnect" {
					wantCalls = 2
				}
				if calls.Load() != wantCalls {
					t.Fatalf("%s calls = %d, want %d (sleeps=%v)", mode, calls.Load(), wantCalls, *sleeps)
				}
			})
		}
	})
}
