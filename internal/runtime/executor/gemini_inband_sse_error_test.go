package executor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func issue8951RequestPayload(format sdktranslator.Format) []byte {
	switch format {
	case sdktranslator.FormatOpenAI:
		return []byte(`{"model":"gemini-2.5-flash","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	case sdktranslator.FormatClaude:
		return []byte(`{"model":"gemini-2.5-flash","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	case sdktranslator.FormatOpenAIResponse:
		return []byte(`{"model":"gemini-2.5-flash","stream":true,"input":"hi"}`)
	default:
		return []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
	}
}

func TestGeminiAndVertexExecuteStream_InBandSSEErrorSurfacesRealStatus(t *testing.T) {
	providers := []string{"gemini", "vertex_api_key", "vertex_service_account"}
	formats := []struct {
		name   string
		format sdktranslator.Format
	}{
		{name: "openai", format: sdktranslator.FormatOpenAI},
		{name: "claude", format: sdktranslator.FormatClaude},
		{name: "gemini", format: sdktranslator.FormatGemini},
		{name: "openai_response", format: sdktranslator.FormatOpenAIResponse},
	}

	const sse503 = "\n\ndata: {\"error\":{\"code\":503,\"message\":\"This model is currently experiencing high demand. Spikes in demand are usually temporary. Please try again later.\",\"status\":\"UNAVAILABLE\"}}\n\n"
	const sseWrapped500 = "\n\ndata: {\"response\":{\"error\":{\"code\":500,\"message\":\"backend unavailable\",\"status\":\"INTERNAL\"}}}\n\n"
	const sseStatusCode503 = "\n\ndata: {\"error\":{\"status_code\":503,\"message\":\"proxy overloaded\"}}\n\n"
	const sseGRPC14 = "\n\ndata: {\"error\":{\"code\":14,\"message\":\"rpc unavailable\",\"status\":\"UNAVAILABLE\"}}\n\n"
	const sseOutOfRange = "\n\ndata: {\"error\":{\"code\":999,\"message\":\"unexpected code\"}}\n\n"
	const sse429RetryInfo = "\n\ndata: {\"error\":{\"code\":429,\"message\":\"quota exceeded\",\"status\":\"RESOURCE_EXHAUSTED\",\"details\":[{\"@type\":\"type.googleapis.com/google.rpc.RetryInfo\",\"retryDelay\":\"17s\"}]}}\n\n"
	const sse429NoRetryInfo = "\n\ndata: {\"error\":{\"code\":429,\"message\":\"quota exceeded\",\"status\":\"RESOURCE_EXHAUSTED\"}}\n\n"

	for _, provider := range providers {
		t.Run(provider, func(t *testing.T) {
			for _, fc := range formats {
				t.Run("heartbeats_then_inband_503/"+fc.name, func(t *testing.T) {
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if r.URL.Path == "/token" {
							w.Header().Set("Content-Type", "application/json")
							_, _ = io.WriteString(w, `{"access_token":"local-token","token_type":"Bearer","expires_in":3600}`)
							return
						}
						w.Header().Set("Content-Type", "text/event-stream")
						w.WriteHeader(http.StatusOK)
						_, _ = io.WriteString(w, sse503)
					}))
					defer server.Close()

					ctx, exec, auth := issue6258Executor(t, provider, server.URL)
					reqPayload := issue8951RequestPayload(fc.format)
					res, errExec := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{
						Model:   "gemini-2.5-flash",
						Payload: reqPayload,
					}, cliproxyexecutor.Options{
						SourceFormat:    fc.format,
						ResponseFormat:  fc.format,
						OriginalRequest: reqPayload,
						Stream:          true,
					})
					if errExec != nil {
						t.Fatalf("ExecuteStream() setup error = %v", errExec)
					}

					var payloads [][]byte
					var streamErr error
					for chunk := range res.Chunks {
						if len(chunk.Payload) > 0 {
							payloads = append(payloads, chunk.Payload)
						}
						if chunk.Err != nil {
							streamErr = chunk.Err
						}
					}

					if len(payloads) != 0 {
						t.Fatalf("emitted %d payload chunk(s) before error, want 0: %q", len(payloads), payloads)
					}
					if streamErr == nil {
						t.Fatal("ExecuteStream() chunk.Err = nil, want 503 status error")
					}
					var sc cliproxyexecutor.StatusError
					if !errors.As(streamErr, &sc) {
						t.Fatalf("streamErr = %T (%v), want StatusError", streamErr, streamErr)
					}
					if sc.StatusCode() != http.StatusServiceUnavailable {
						t.Fatalf("StatusCode() = %d, want %d (err=%v)", sc.StatusCode(), http.StatusServiceUnavailable, streamErr)
					}
					var truncErr cliproxyexecutor.StreamTruncatedError
					if errors.As(streamErr, &truncErr) && truncErr.IsStreamTruncated() {
						t.Fatalf("in-band SSE error must not be classified as stream_truncated: %v", streamErr)
					}
					if !strings.Contains(streamErr.Error(), "experiencing high demand") {
						t.Fatalf("streamErr = %q, want original upstream error message", streamErr.Error())
					}
				})

				t.Run("multiline_sse_inband_503/"+fc.name, func(t *testing.T) {
					const multilineSSE503 = "\n\ndata: {\"error\":{\ndata: \"code\":503,\"message\":\"overloaded\"}}\n\n"
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if r.URL.Path == "/token" {
							w.Header().Set("Content-Type", "application/json")
							_, _ = io.WriteString(w, `{"access_token":"local-token","token_type":"Bearer","expires_in":3600}`)
							return
						}
						w.Header().Set("Content-Type", "text/event-stream")
						w.WriteHeader(http.StatusOK)
						_, _ = io.WriteString(w, multilineSSE503)
					}))
					defer server.Close()

					ctx, exec, auth := issue6258Executor(t, provider, server.URL)
					reqPayload := issue8951RequestPayload(fc.format)
					res, errExec := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{
						Model:   "gemini-2.5-flash",
						Payload: reqPayload,
					}, cliproxyexecutor.Options{
						SourceFormat:    fc.format,
						ResponseFormat:  fc.format,
						OriginalRequest: reqPayload,
						Stream:          true,
					})
					if errExec != nil {
						t.Fatalf("ExecuteStream() setup error = %v", errExec)
					}

					var payloads [][]byte
					var streamErr error
					for chunk := range res.Chunks {
						if len(chunk.Payload) > 0 {
							payloads = append(payloads, chunk.Payload)
						}
						if chunk.Err != nil {
							streamErr = chunk.Err
						}
					}

					if len(payloads) != 0 {
						t.Fatalf("emitted %d payload chunk(s) before error, want 0: %q", len(payloads), payloads)
					}
					if streamErr == nil {
						t.Fatal("ExecuteStream() chunk.Err = nil, want 503 status error")
					}
					var sc cliproxyexecutor.StatusError
					if !errors.As(streamErr, &sc) || sc.StatusCode() != http.StatusServiceUnavailable {
						t.Fatalf("streamErr = %T (%v), want status 503", streamErr, streamErr)
					}
					var truncErr cliproxyexecutor.StreamTruncatedError
					if errors.As(streamErr, &truncErr) && truncErr.IsStreamTruncated() {
						t.Fatalf("multiline in-band SSE error must not be stream_truncated: %v", streamErr)
					}
					if !strings.Contains(streamErr.Error(), "overloaded") {
						t.Fatalf("streamErr = %q, want original upstream error message", streamErr.Error())
					}
				})
			}

			errorCases := []struct {
				name           string
				headerRetry    string
				body           string
				wantStatus     int
				wantRetryAfter *time.Duration
			}{
				{
					name:       "wrapped_response_error_500",
					body:       sseWrapped500,
					wantStatus: http.StatusInternalServerError,
				},
				{
					name:       "status_code_field_503",
					body:       sseStatusCode503,
					wantStatus: http.StatusServiceUnavailable,
				},
				{
					name:       "grpc_code_14_maps_to_503",
					body:       sseGRPC14,
					wantStatus: http.StatusServiceUnavailable,
				},
				{
					name:       "out_of_range_code_defaults_to_502",
					body:       sseOutOfRange,
					wantStatus: http.StatusBadGateway,
				},
				{
					name:           "429_preserves_retry_info_and_ignores_http200_retry_after",
					headerRetry:    "999",
					body:           sse429RetryInfo,
					wantStatus:     http.StatusTooManyRequests,
					wantRetryAfter: func() *time.Duration { d := 17 * time.Second; return &d }(),
				},
				{
					name:           "429_without_retry_info_ignores_http200_retry_after",
					headerRetry:    "999",
					body:           sse429NoRetryInfo,
					wantStatus:     http.StatusTooManyRequests,
					wantRetryAfter: nil,
				},
			}

			for _, tc := range errorCases {
				t.Run(tc.name, func(t *testing.T) {
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if r.URL.Path == "/token" {
							w.Header().Set("Content-Type", "application/json")
							_, _ = io.WriteString(w, `{"access_token":"local-token","token_type":"Bearer","expires_in":3600}`)
							return
						}
						if tc.headerRetry != "" {
							w.Header().Set("Retry-After", tc.headerRetry)
						}
						w.Header().Set("Content-Type", "text/event-stream")
						w.WriteHeader(http.StatusOK)
						_, _ = io.WriteString(w, tc.body)
					}))
					defer server.Close()

					ctx, exec, auth := issue6258Executor(t, provider, server.URL)
					reqPayload := issue8951RequestPayload(sdktranslator.FormatOpenAI)
					res, errExec := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{
						Model:   "gemini-2.5-flash",
						Payload: reqPayload,
					}, cliproxyexecutor.Options{
						SourceFormat:    sdktranslator.FormatOpenAI,
						ResponseFormat:  sdktranslator.FormatOpenAI,
						OriginalRequest: reqPayload,
						Stream:          true,
					})
					if errExec != nil {
						t.Fatalf("ExecuteStream() setup error = %v", errExec)
					}

					var streamErr error
					for chunk := range res.Chunks {
						if chunk.Err != nil {
							streamErr = chunk.Err
						}
					}
					if streamErr == nil {
						t.Fatalf("ExecuteStream() chunk.Err = nil, want status %d", tc.wantStatus)
					}
					var sc cliproxyexecutor.StatusError
					if !errors.As(streamErr, &sc) {
						t.Fatalf("streamErr = %T (%v), want StatusError", streamErr, streamErr)
					}
					if sc.StatusCode() != tc.wantStatus {
						t.Fatalf("StatusCode() = %d, want %d (err=%v)", sc.StatusCode(), tc.wantStatus, streamErr)
					}
					var truncErr cliproxyexecutor.StreamTruncatedError
					if errors.As(streamErr, &truncErr) && truncErr.IsStreamTruncated() {
						t.Fatalf("in-band SSE error must not be stream_truncated: %v", streamErr)
					}
					type retryAfterProvider interface {
						RetryAfter() *time.Duration
					}
					var gotRetry *time.Duration
					var rp retryAfterProvider
					if errors.As(streamErr, &rp) {
						gotRetry = rp.RetryAfter()
					}
					if tc.wantRetryAfter == nil {
						if gotRetry != nil {
							t.Fatalf("RetryAfter() = %v, want nil", *gotRetry)
						}
					} else {
						if gotRetry == nil || *gotRetry != *tc.wantRetryAfter {
							t.Fatalf("RetryAfter() = %v, want %v", gotRetry, *tc.wantRetryAfter)
						}
					}
				})
			}

			t.Run("mid_stream_inband_503_after_partial_content", func(t *testing.T) {
				const midStream = "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"partial\"}]}}]}\n\n" + sse503
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/token" {
						w.Header().Set("Content-Type", "application/json")
						_, _ = io.WriteString(w, `{"access_token":"local-token","token_type":"Bearer","expires_in":3600}`)
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, midStream)
				}))
				defer server.Close()

				ctx, exec, auth := issue6258Executor(t, provider, server.URL)
				reqPayload := issue8951RequestPayload(sdktranslator.FormatOpenAI)
				res, errExec := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{
					Model:   "gemini-2.5-flash",
					Payload: reqPayload,
				}, cliproxyexecutor.Options{
					SourceFormat:    sdktranslator.FormatOpenAI,
					ResponseFormat:  sdktranslator.FormatOpenAI,
					OriginalRequest: reqPayload,
					Stream:          true,
				})
				if errExec != nil {
					t.Fatalf("ExecuteStream() setup error = %v", errExec)
				}

				var streamErr error
				for chunk := range res.Chunks {
					if chunk.Err != nil {
						streamErr = chunk.Err
					}
				}
				if streamErr == nil {
					t.Fatal("ExecuteStream() chunk.Err = nil, want 503 status error")
				}
				var sc cliproxyexecutor.StatusError
				if !errors.As(streamErr, &sc) || sc.StatusCode() != http.StatusServiceUnavailable {
					t.Fatalf("streamErr = %T (%v), want status 503", streamErr, streamErr)
				}
				var truncErr cliproxyexecutor.StreamTruncatedError
				if errors.As(streamErr, &truncErr) && truncErr.IsStreamTruncated() {
					t.Fatalf("mid-stream in-band error must not be stream_truncated: %v", streamErr)
				}
			})

			t.Run("null_error_or_candidates_present_succeeds", func(t *testing.T) {
				for _, tc := range []struct {
					name string
					body string
				}{
					{
						name: "null_error_frame_then_candidate",
						body: "data: {\"error\":null}\n\ndata: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}]}\n\n",
					},
					{
						name: "candidates_present_alongside_error_field",
						body: "data: {\"error\":{\"code\":503},\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}]}\n\n",
					},
					{
						name: "multiline_sse_normal_candidate_succeeds",
						body: "data: {\"candidates\":[{\ndata: \"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"split ok\"}]},\"finishReason\":\"STOP\"}]}\n\n",
					},
				} {
					t.Run(tc.name, func(t *testing.T) {
						server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
							if r.URL.Path == "/token" {
								w.Header().Set("Content-Type", "application/json")
								_, _ = io.WriteString(w, `{"access_token":"local-token","token_type":"Bearer","expires_in":3600}`)
								return
							}
							w.Header().Set("Content-Type", "text/event-stream")
							w.WriteHeader(http.StatusOK)
							_, _ = io.WriteString(w, tc.body)
						}))
						defer server.Close()

						ctx, exec, auth := issue6258Executor(t, provider, server.URL)
						reqPayload := issue8951RequestPayload(sdktranslator.FormatOpenAI)
						res, errExec := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{
							Model:   "gemini-2.5-flash",
							Payload: reqPayload,
						}, cliproxyexecutor.Options{
							SourceFormat:    sdktranslator.FormatOpenAI,
							ResponseFormat:  sdktranslator.FormatOpenAI,
							OriginalRequest: reqPayload,
							Stream:          true,
						})
						if errExec != nil {
							t.Fatalf("ExecuteStream() setup error = %v", errExec)
						}

						var streamErr error
						var payloads int
						for chunk := range res.Chunks {
							if len(chunk.Payload) > 0 {
								payloads++
							}
							if chunk.Err != nil {
								streamErr = chunk.Err
							}
						}
						if streamErr != nil {
							t.Fatalf("ExecuteStream() unexpected chunk.Err = %v", streamErr)
						}
						if payloads == 0 {
							t.Fatal("ExecuteStream() emitted 0 payloads, want normal response")
						}
					})
				}
			})

			t.Run("genuine_truncation_keeps_stream_truncated", func(t *testing.T) {
				const truncated = "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"cut off\"}]}}]}\n\n"
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/token" {
						w.Header().Set("Content-Type", "application/json")
						_, _ = io.WriteString(w, `{"access_token":"local-token","token_type":"Bearer","expires_in":3600}`)
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, truncated)
				}))
				defer server.Close()

				ctx, exec, auth := issue6258Executor(t, provider, server.URL)
				reqPayload := issue8951RequestPayload(sdktranslator.FormatOpenAI)
				res, errExec := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{
					Model:   "gemini-2.5-flash",
					Payload: reqPayload,
				}, cliproxyexecutor.Options{
					SourceFormat:    sdktranslator.FormatOpenAI,
					ResponseFormat:  sdktranslator.FormatOpenAI,
					OriginalRequest: reqPayload,
					Stream:          true,
				})
				if errExec != nil {
					t.Fatalf("ExecuteStream() setup error = %v", errExec)
				}

				var streamErr error
				for chunk := range res.Chunks {
					if chunk.Err != nil {
						streamErr = chunk.Err
					}
				}
				if streamErr == nil {
					t.Fatal("ExecuteStream() chunk.Err = nil, want 502 stream_truncated")
				}
				var sc cliproxyexecutor.StatusError
				if !errors.As(streamErr, &sc) || sc.StatusCode() != http.StatusBadGateway {
					t.Fatalf("streamErr = %T (%v), want 502", streamErr, streamErr)
				}
				var truncErr cliproxyexecutor.StreamTruncatedError
				if !errors.As(streamErr, &truncErr) || !truncErr.IsStreamTruncated() {
					t.Fatalf("genuine truncated stream must keep IsStreamTruncated()==true, got %T (%v)", streamErr, streamErr)
				}
			})
		})
	}
}

func TestGeminiExecuteStream_InBandSSEErrorTriggersCooldownAndFailover(t *testing.T) {
	const model = "gemini-2.5-flash"
	const inBand503 = "\n\ndata: {\"error\":{\"code\":503,\"message\":\"This model is currently experiencing high demand.\",\"status\":\"UNAVAILABLE\"}}\n\n"
	const complete = "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"recovered\"}]},\"finishReason\":\"STOP\"}]}\n\n"

	t.Run("first_credential_inband_503_cools_and_fails_over_to_second", func(t *testing.T) {
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if n == 1 {
				_, _ = io.WriteString(w, inBand503)
				return
			}
			_, _ = io.WriteString(w, complete)
		}))
		defer server.Close()

		cfg := &config.Config{}
		manager := cliproxyauth.NewManager(nil, &cliproxyauth.RoundRobinSelector{}, nil)
		manager.SetConfig(cfg)
		manager.SetRetryConfig(0, 0, 0)
		manager.RegisterExecutor(NewGeminiExecutor(cfg))

		for i := 0; i < 2; i++ {
			id := fmt.Sprintf("issue8951-failover-%d", i)
			registry.GetGlobalRegistry().RegisterClient(id, "gemini", []*registry.ModelInfo{{ID: model}})
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
			if _, errReg := manager.Register(context.Background(), &cliproxyauth.Auth{
				ID: id, Provider: "gemini", Status: cliproxyauth.StatusActive,
				Attributes: map[string]string{"api_key": fmt.Sprintf("key-%d", i), "base_url": server.URL},
			}); errReg != nil {
				t.Fatal(errReg)
			}
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		reqPayload := issue8951RequestPayload(sdktranslator.FormatOpenAI)
		res, errStream := manager.ExecuteStream(ctx, []string{"gemini"}, cliproxyexecutor.Request{
			Model:   model,
			Payload: reqPayload,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatOpenAI,
			ResponseFormat:  sdktranslator.FormatOpenAI,
			OriginalRequest: reqPayload,
			Stream:          true,
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v, want failover success", errStream)
		}

		var gotPayloads []string
		for chunk := range res.Chunks {
			if chunk.Err != nil {
				t.Fatalf("unexpected chunk.Err after failover = %v", chunk.Err)
			}
			if len(chunk.Payload) > 0 {
				gotPayloads = append(gotPayloads, string(chunk.Payload))
			}
		}
		if calls.Load() != 2 {
			t.Fatalf("upstream calls = %d, want 2 (failover to second credential)", calls.Load())
		}
		if !strings.Contains(strings.Join(gotPayloads, ""), "recovered") {
			t.Fatalf("payloads = %q, want recovered content from second credential", gotPayloads)
		}

		cooled := 0
		for _, auth := range manager.List() {
			if state := auth.ModelStates[model]; state != nil && state.Unavailable && state.NextRetryAfter.After(time.Now()) {
				cooled++
			}
		}
		if cooled != 1 {
			t.Fatalf("cooled credentials = %d, want 1", cooled)
		}
	})

	t.Run("all_credentials_inband_503_cools_all_and_returns_503", func(t *testing.T) {
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, inBand503)
		}))
		defer server.Close()

		cfg := &config.Config{}
		manager := cliproxyauth.NewManager(nil, &cliproxyauth.RoundRobinSelector{}, nil)
		manager.SetConfig(cfg)
		manager.SetRetryConfig(0, 0, 0)
		manager.RegisterExecutor(NewGeminiExecutor(cfg))

		for i := 0; i < 2; i++ {
			id := fmt.Sprintf("issue8951-all503-%d", i)
			registry.GetGlobalRegistry().RegisterClient(id, "gemini", []*registry.ModelInfo{{ID: model}})
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
			if _, errReg := manager.Register(context.Background(), &cliproxyauth.Auth{
				ID: id, Provider: "gemini", Status: cliproxyauth.StatusActive,
				Attributes: map[string]string{"api_key": fmt.Sprintf("key-%d", i), "base_url": server.URL},
			}); errReg != nil {
				t.Fatal(errReg)
			}
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		reqPayload := issue8951RequestPayload(sdktranslator.FormatOpenAI)
		res, errStream := manager.ExecuteStream(ctx, []string{"gemini"}, cliproxyexecutor.Request{
			Model:   model,
			Payload: reqPayload,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatOpenAI,
			ResponseFormat:  sdktranslator.FormatOpenAI,
			OriginalRequest: reqPayload,
			Stream:          true,
		})
		var observedErr error = errStream
		if res != nil {
			for chunk := range res.Chunks {
				if chunk.Err != nil {
					observedErr = chunk.Err
				}
			}
		}
		if observedErr == nil {
			t.Fatal("expected 503 error when all credentials return in-band 503")
		}
		var sc cliproxyexecutor.StatusError
		if !errors.As(observedErr, &sc) || sc.StatusCode() != http.StatusServiceUnavailable {
			t.Fatalf("observedErr = %T (%v), want status 503", observedErr, observedErr)
		}
		if calls.Load() != 2 {
			t.Fatalf("upstream calls = %d, want 2", calls.Load())
		}
		cooled := 0
		for _, auth := range manager.List() {
			if state := auth.ModelStates[model]; state != nil && state.Unavailable && state.NextRetryAfter.After(time.Now()) {
				cooled++
			}
		}
		if cooled != 2 {
			t.Fatalf("cooled credentials = %d, want 2", cooled)
		}
	})

	t.Run("native_gemini_passthrough_inband_503_cools_and_fails_over", func(t *testing.T) {
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if n == 1 {
				_, _ = io.WriteString(w, inBand503)
				return
			}
			_, _ = io.WriteString(w, complete)
		}))
		defer server.Close()

		cfg := &config.Config{}
		manager := cliproxyauth.NewManager(nil, &cliproxyauth.RoundRobinSelector{}, nil)
		manager.SetConfig(cfg)
		manager.SetRetryConfig(0, 0, 0)
		manager.RegisterExecutor(NewGeminiExecutor(cfg))

		for i := 0; i < 2; i++ {
			id := fmt.Sprintf("issue8951-gemini-passthrough-%d", i)
			registry.GetGlobalRegistry().RegisterClient(id, "gemini", []*registry.ModelInfo{{ID: model}})
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
			if _, errReg := manager.Register(context.Background(), &cliproxyauth.Auth{
				ID: id, Provider: "gemini", Status: cliproxyauth.StatusActive,
				Attributes: map[string]string{"api_key": fmt.Sprintf("key-%d", i), "base_url": server.URL},
			}); errReg != nil {
				t.Fatal(errReg)
			}
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		reqPayload := issue8951RequestPayload(sdktranslator.FormatGemini)
		res, errStream := manager.ExecuteStream(ctx, []string{"gemini"}, cliproxyexecutor.Request{
			Model:   model,
			Payload: reqPayload,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatGemini,
			ResponseFormat:  sdktranslator.FormatGemini,
			OriginalRequest: reqPayload,
			Stream:          true,
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v, want failover success", errStream)
		}

		var gotPayloads []string
		for chunk := range res.Chunks {
			if chunk.Err != nil {
				t.Fatalf("unexpected chunk.Err after failover = %v", chunk.Err)
			}
			if len(chunk.Payload) > 0 {
				gotPayloads = append(gotPayloads, string(chunk.Payload))
			}
		}
		if calls.Load() != 2 {
			t.Fatalf("upstream calls = %d, want 2", calls.Load())
		}
		joined := strings.Join(gotPayloads, "")
		if !strings.Contains(joined, "recovered") || strings.Contains(joined, "experiencing high demand") {
			t.Fatalf("payloads = %q, want recovered content without leaked error chunk", gotPayloads)
		}
	})

	t.Run("multiline_sse_inband_503_cools_and_fails_over", func(t *testing.T) {
		const multiline503 = "\n\ndata: {\"error\":{\ndata: \"code\":503,\"message\":\"overloaded\"}}\n\n"
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if n == 1 {
				_, _ = io.WriteString(w, multiline503)
				return
			}
			_, _ = io.WriteString(w, complete)
		}))
		defer server.Close()

		cfg := &config.Config{}
		manager := cliproxyauth.NewManager(nil, &cliproxyauth.RoundRobinSelector{}, nil)
		manager.SetConfig(cfg)
		manager.SetRetryConfig(0, 0, 0)
		manager.RegisterExecutor(NewGeminiExecutor(cfg))

		for i := 0; i < 2; i++ {
			id := fmt.Sprintf("issue8951-multiline-failover-%d", i)
			registry.GetGlobalRegistry().RegisterClient(id, "gemini", []*registry.ModelInfo{{ID: model}})
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
			if _, errReg := manager.Register(context.Background(), &cliproxyauth.Auth{
				ID: id, Provider: "gemini", Status: cliproxyauth.StatusActive,
				Attributes: map[string]string{"api_key": fmt.Sprintf("key-%d", i), "base_url": server.URL},
			}); errReg != nil {
				t.Fatal(errReg)
			}
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		reqPayload := issue8951RequestPayload(sdktranslator.FormatOpenAI)
		res, errStream := manager.ExecuteStream(ctx, []string{"gemini"}, cliproxyexecutor.Request{
			Model:   model,
			Payload: reqPayload,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatOpenAI,
			ResponseFormat:  sdktranslator.FormatOpenAI,
			OriginalRequest: reqPayload,
			Stream:          true,
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v, want failover success", errStream)
		}

		var gotPayloads []string
		for chunk := range res.Chunks {
			if chunk.Err != nil {
				t.Fatalf("unexpected chunk.Err after failover = %v", chunk.Err)
			}
			if len(chunk.Payload) > 0 {
				gotPayloads = append(gotPayloads, string(chunk.Payload))
			}
		}
		if calls.Load() != 2 {
			t.Fatalf("upstream calls = %d, want 2", calls.Load())
		}
		if !strings.Contains(strings.Join(gotPayloads, ""), "recovered") {
			t.Fatalf("payloads = %q, want recovered content", gotPayloads)
		}
		cooled := 0
		for _, auth := range manager.List() {
			if state := auth.ModelStates[model]; state != nil && state.Unavailable && state.NextRetryAfter.After(time.Now()) {
				cooled++
			}
		}
		if cooled != 1 {
			t.Fatalf("cooled credentials = %d, want 1", cooled)
		}
	})
}

func TestGeminiInBandErrorEdgeCases(t *testing.T) {
	cases := []struct {
		name       string
		payload    string
		wantMatch  bool
		wantStatus int
	}{
		{name: "empty", payload: "", wantMatch: false},
		{name: "malformed_json", payload: `{"error":{"code":503`, wantMatch: false},
		{name: "null_error", payload: `{"error":null}`, wantMatch: false},
		{name: "false_error", payload: `{"error":false}`, wantMatch: false},
		{name: "empty_string_error", payload: `{"error":"   "}`, wantMatch: false},
		{name: "candidates_present", payload: `{"candidates":[{"content":{"parts":[{"text":"hi"}]}}],"error":{"code":503}}`, wantMatch: false},
		{name: "response_candidates_present", payload: `{"response":{"candidates":[{"content":{"parts":[{"text":"hi"}]}}],"error":{"code":503}}}`, wantMatch: false},
		{name: "empty_candidates_with_error", payload: `{"candidates":[],"error":{"code":503,"message":"overload"}}`, wantMatch: true, wantStatus: http.StatusServiceUnavailable},
		{name: "string_error_defaults_502", payload: `{"error":"upstream overloaded"}`, wantMatch: true, wantStatus: http.StatusBadGateway},
		{name: "empty_error_object_defaults_502", payload: `{"error":{}}`, wantMatch: true, wantStatus: http.StatusBadGateway},
		{name: "status_only_resource_exhausted", payload: `{"error":{"status":"RESOURCE_EXHAUSTED","message":"rate limited"}}`, wantMatch: true, wantStatus: http.StatusTooManyRequests},
		{name: "invalid_code_falls_back_to_status_code", payload: `{"error":{"code":200,"status_code":503,"message":"proxy 503"}}`, wantMatch: true, wantStatus: http.StatusServiceUnavailable},
		{name: "wrapped_response_error_400", payload: `{"response":{"error":{"code":400,"message":"bad request"}}}`, wantMatch: true, wantStatus: http.StatusBadRequest},
		{name: "boolean_true_code_falls_back_to_502", payload: `{"error":{"code":true}}`, wantMatch: true, wantStatus: http.StatusBadGateway},
		{name: "boolean_true_code_uses_valid_status_string", payload: `{"error":{"code":true,"status":"UNAVAILABLE"}}`, wantMatch: true, wantStatus: http.StatusServiceUnavailable},
		{name: "boolean_false_code_uses_valid_status_string", payload: `{"error":{"code":false,"status":"RESOURCE_EXHAUSTED"}}`, wantMatch: true, wantStatus: http.StatusTooManyRequests},
		{name: "float_code_falls_back_to_502", payload: `{"error":{"code":503.7}}`, wantMatch: true, wantStatus: http.StatusBadGateway},
		{name: "float_code_falls_back_to_integer_status_code", payload: `{"error":{"code":503.7,"status_code":503}}`, wantMatch: true, wantStatus: http.StatusServiceUnavailable},
		{name: "float_zero_fraction_code_falls_back_to_502", payload: `{"error":{"code":503.0}}`, wantMatch: true, wantStatus: http.StatusBadGateway},
		{name: "scientific_notation_code_falls_back_to_502", payload: `{"error":{"code":5e2}}`, wantMatch: true, wantStatus: http.StatusBadGateway},
		{name: "boolean_status_code_falls_back_to_502", payload: `{"error":{"status_code":true}}`, wantMatch: true, wantStatus: http.StatusBadGateway},
		{name: "non_string_status_ignored", payload: `{"error":{"code":true,"status":true}}`, wantMatch: true, wantStatus: http.StatusBadGateway},
		{name: "string_integer_code_parsed", payload: `{"error":{"code":"503","message":"string code"}}`, wantMatch: true, wantStatus: http.StatusServiceUnavailable},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotErr, ok := geminiInBandError([]byte(tc.payload))
			if ok != tc.wantMatch {
				t.Fatalf("geminiInBandError(%q) matched = %t, want %t (err=%+v)", tc.payload, ok, tc.wantMatch, gotErr)
			}
			if !tc.wantMatch {
				return
			}
			if gotErr.StatusCode() != tc.wantStatus {
				t.Fatalf("StatusCode() = %d, want %d", gotErr.StatusCode(), tc.wantStatus)
			}
			if gotErr.IsStreamTruncated() {
				t.Fatalf("IsStreamTruncated() = true, want false")
			}
		})
	}
}
