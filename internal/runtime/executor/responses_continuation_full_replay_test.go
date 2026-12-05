package executor

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type continuationTestExecutor interface {
	Execute(context.Context, *cliproxyauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error)
	ExecuteStream(context.Context, *cliproxyauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error)
}

type countingRoundTripper struct{ calls atomic.Int32 }

func (c *countingRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	c.calls.Add(1)
	return nil, errors.New("continuation test: network access is not expected")
}

// runContinuation executes one request and drains any stream so that a
// failure reported mid-stream is returned like an Execute error.
func runContinuation(ctx context.Context, exec continuationTestExecutor, auth *cliproxyauth.Auth, payload []byte, opts cliproxyexecutor.Options) error {
	req := cliproxyexecutor.Request{Model: ojson.GetBytesNoCopy(payload, "model").String(), Payload: payload}
	if !opts.Stream {
		_, err := exec.Execute(ctx, auth, req, opts)
		return err
	}
	result, err := exec.ExecuteStream(ctx, auth, req, opts)
	if err != nil {
		return err
	}
	var streamErr error
	if result != nil && result.Chunks != nil {
		for chunk := range result.Chunks {
			if chunk.Err != nil && streamErr == nil {
				streamErr = chunk.Err
			}
		}
	}
	return streamErr
}

func TestNativeExecutorsRejectPointerOnlyResponsesContinuation(t *testing.T) {
	cfg := &config.Config{}
	executors := []struct {
		name  string
		exec  continuationTestExecutor
		model string
	}{
		{"codex", NewCodexExecutor(cfg), "gpt-5.5"},
		{"claude", NewClaudeExecutor(cfg), "claude-opus-5-5"},
		{"xai", NewXAIExecutor(cfg), "grok-4.3"},
		{"antigravity", NewAntigravityExecutor(cfg), "gemini-3-flash"},
	}
	for _, tc := range executors {
		for _, stream := range []bool{false, true} {
			name := tc.name + "/execute"
			if stream {
				name = tc.name + "/stream"
			}
			t.Run(name, func(t *testing.T) {
				transport := &countingRoundTripper{}
				// No gin context: SDK and library callers are covered too.
				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
				auth := &cliproxyauth.Auth{ID: "continuation-" + tc.name, Provider: tc.name, Attributes: map[string]string{
					"api_key": "fixture-key", "base_url": "http://continuation.invalid",
				}}
				payload := []byte(`{"model":"` + tc.model + `","previous_response_id":"resp_prior","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"next"}]}]}`)

				err := runContinuation(ctx, tc.exec, auth, payload, cliproxyexecutor.Options{
					SourceFormat: sdktranslator.FormatOpenAIResponse,
					Stream:       stream,
				})

				var replay helps.ResponsesFullReplayRequiredError
				if !errors.As(err, &replay) {
					t.Fatalf("want ResponsesFullReplayRequiredError, got %v", err)
				}
				if calls := transport.calls.Load(); calls != 0 {
					t.Fatalf("network calls = %d, want 0 before rejection", calls)
				}
			})
		}
	}
}

// TestNativeExecutorsRejectPointerOnDownstreamWebsocketTurns covers HTTP
// executors serving a downstream WebSocket turn, such as an auto executor's
// HTTP fallback: they would drop the pointer too, so they must ask the
// client for full context instead of answering without it.
func TestNativeExecutorsRejectPointerOnDownstreamWebsocketTurns(t *testing.T) {
	cfg := &config.Config{}
	executors := []struct {
		name  string
		exec  continuationTestExecutor
		model string
	}{
		{"codex", NewCodexExecutor(cfg), "gpt-5.5"},
		{"claude", NewClaudeExecutor(cfg), "claude-opus-5-5"},
		{"xai", NewXAIExecutor(cfg), "grok-4.3"},
		{"antigravity", NewAntigravityExecutor(cfg), "gemini-3-flash"},
	}
	for _, tc := range executors {
		for _, stream := range []bool{false, true} {
			name := tc.name + "/execute"
			if stream {
				name = tc.name + "/stream"
			}
			t.Run(name, func(t *testing.T) {
				transport := &countingRoundTripper{}
				ctx := cliproxyexecutor.WithDownstreamWebsocket(context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport)))
				auth := &cliproxyauth.Auth{ID: "continuation-ws-" + tc.name, Provider: tc.name, Attributes: map[string]string{
					"api_key": "fixture-key", "base_url": "http://continuation.invalid",
				}}
				payload := []byte(`{"model":"` + tc.model + `","previous_response_id":"resp_prior","event_id":"evt_1","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"next"}]}]}`)

				err := runContinuation(ctx, tc.exec, auth, payload, cliproxyexecutor.Options{
					SourceFormat: sdktranslator.FormatOpenAIResponse,
					Stream:       stream,
				})

				var turnErr *cliproxyexecutor.UpstreamWebsocketTurnError
				if !errors.As(err, &turnErr) || !turnErr.FullContextRequired || turnErr.EventID != "evt_1" {
					t.Fatalf("want a full-context-required websocket turn error for event evt_1, got %v", err)
				}
				if calls := transport.calls.Load(); calls != 0 {
					t.Fatalf("network calls = %d, want 0 before rejection", calls)
				}
			})
		}
	}
}

// TestNativeExecutorsForwardPointerOnCompactionRoutes proves the exemptions:
// these routes send previous_response_id upstream instead of dropping it.
func TestNativeExecutorsForwardPointerOnCompactionRoutes(t *testing.T) {
	cases := []struct {
		name     string
		provider string
		newExec  func(*config.Config) continuationTestExecutor
		model    string
		opts     cliproxyexecutor.Options
		input    string
	}{
		{
			name: "codex_compact", provider: "codex", model: "gpt-5.5",
			newExec: func(cfg *config.Config) continuationTestExecutor { return NewCodexExecutor(cfg) },
			opts:    cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse, Alt: "responses/compact"},
			input:   `[{"type":"message","role":"user","content":[{"type":"input_text","text":"next"}]}]`,
		},
		{
			name: "xai_compact", provider: "xai", model: "grok-4.3",
			newExec: func(cfg *config.Config) continuationTestExecutor { return NewXAIExecutor(cfg) },
			opts:    cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse, Alt: "responses/compact"},
			input:   `[{"type":"message","role":"user","content":[{"type":"input_text","text":"next"}]}]`,
		},
		{
			name: "xai_stream_compaction_trigger", provider: "xai", model: "grok-4.3",
			newExec: func(cfg *config.Config) continuationTestExecutor { return NewXAIExecutor(cfg) },
			opts:    cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse, Stream: true},
			input:   `[{"type":"message","role":"user","content":[{"type":"input_text","text":"next"}]},{"type":"compaction_trigger"}]`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var forwarded atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				if ojson.GetBytesNoCopy(body, "previous_response_id").String() == "resp_prior" {
					forwarded.Add(1)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"message":"fixture stop","type":"invalid_request_error"}}`)
			}))
			defer server.Close()
			auth := &cliproxyauth.Auth{ID: "continuation-" + tc.name, Provider: tc.provider, Attributes: map[string]string{
				"api_key": "fixture-key", "base_url": server.URL,
			}}
			payload := []byte(`{"model":"` + tc.model + `","previous_response_id":"resp_prior","input":` + tc.input + `}`)

			err := runContinuation(context.Background(), tc.newExec(&config.Config{}), auth, payload, tc.opts)

			var replay helps.ResponsesFullReplayRequiredError
			if errors.As(err, &replay) {
				t.Fatalf("compaction route was rejected with full_replay_required")
			}
			if forwarded.Load() == 0 {
				t.Fatalf("previous_response_id was not forwarded upstream (err %v)", err)
			}
		})
	}
}

func TestXAINonStreamCompactionTriggerStillRequiresFullReplay(t *testing.T) {
	transport := &countingRoundTripper{}
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	auth := &cliproxyauth.Auth{ID: "continuation-xai-trigger", Provider: "xai", Attributes: map[string]string{
		"api_key": "fixture-key", "base_url": "http://continuation.invalid",
	}}
	payload := []byte(`{"model":"grok-4.3","previous_response_id":"resp_prior","input":[{"type":"message","role":"user","content":"next"},{"type":"compaction_trigger"}]}`)

	err := runContinuation(ctx, NewXAIExecutor(&config.Config{}), auth, payload, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse})

	var replay helps.ResponsesFullReplayRequiredError
	if !errors.As(err, &replay) || transport.calls.Load() != 0 {
		t.Fatalf("want full_replay_required before any network call (err %v, calls %d)", err, transport.calls.Load())
	}
}
