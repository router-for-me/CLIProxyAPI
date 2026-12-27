package executor

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/constant"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/signature/signaturetest"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestGoogleUltraExecutor_ThoughtReplayWithoutClientReasoning(t *testing.T) {
	for _, tc := range []struct {
		name          string
		firstStream   bool
		firstSSE      bool
		secondStream  bool
		truncate      bool
		filter        bool
		modelOverride bool
	}{
		{name: "stream reconnect", firstStream: true, firstSSE: true, secondStream: true},
		{name: "nonstream JSON"},
		{name: "nonstream SSE fallback", firstSSE: true, secondStream: true},
		{name: "truncated stream", firstStream: true, firstSSE: true, secondStream: true, truncate: true},
		{name: "payload filter", firstStream: true, firstSSE: true, filter: true},
		{name: "payload model override", firstStream: true, firstSSE: true, modelOverride: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sig := signaturetest.GeminiTinkEnvelope(31)
			var requests atomic.Int32
			bodies := make(chan []byte, 2)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				bodies <- body
				if requests.Add(1) == 1 {
					if tc.firstSSE {
						w.Header().Set("Content-Type", "text/event-stream")
						frames := []string{
							`{"event_type":"interaction.created","interaction":{"id":"","model":"gemini-4-neon"}}`,
							`{"event_type":"step.start","index":0,"step":{"type":"thought"}}`,
							`{"event_type":"step.delta","index":0,"delta":{"type":"thought_summary","content":{"type":"text","text":"synthetic summary"}}}`,
							`{"event_type":"step.delta","index":0,"delta":{"type":"thought_signature","signature":"` + sig + `"}}`,
							`{"event_type":"step.stop","index":0}`,
							`{"event_type":"step.start","index":1,"step":{"id":"call_fixture","type":"function_call","name":"title","arguments":{}}}`,
							`{"event_type":"step.delta","index":1,"delta":{"type":"arguments_delta","arguments":"{\"a\":1,\"b\":2}"}}`,
							`{"event_type":"step.stop","index":1}`,
						}
						if !tc.truncate {
							frames = append(frames, `{"event_type":"interaction.completed","interaction":{"id":"","status":"requires_action","model":"gemini-4-neon"}}`)
						}
						for _, frame := range frames {
							_, _ = fmt.Fprintf(w, "data: %s\n\n", frame)
						}
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprintf(w, `{"status":"requires_action","model":"gemini-4-neon","steps":[{"type":"thought","summary":[{"type":"text","text":"synthetic summary"}],"signature":%q},{"type":"function_call","id":"call_fixture","name":"title","arguments":{"a":1,"b":2}}]}`, sig)
					return
				}
				if tc.secondStream {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = fmt.Fprint(w, "data: {\"event_type\":\"interaction.completed\",\"interaction\":{\"status\":\"completed\"}}\n\n")
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, `{"status":"completed","steps":[{"type":"model_output","content":[{"type":"text","text":"ok"}]}]}`)
			}))
			defer srv.Close()

			cfg := testGoogleUltraExecutorConfig()
			if tc.filter {
				cfg.Payload.Filter = []config.PayloadFilterRule{{
					Models: []config.PayloadModelRule{{Name: "gemini-4-neon", Protocol: "interactions"}},
					Params: []string{"input.1.signature"},
				}}
			}
			if tc.modelOverride {
				cfg.Payload.Override = []config.PayloadRule{{Models: []config.PayloadModelRule{{Name: "gemini-4-neon", Protocol: "interactions"}}, Params: map[string]any{"model": "gemini-4-hydrogen"}}}
			}
			exec := NewGoogleUltraExecutor(cfg)
			auth := &cliproxyauth.Auth{ID: "fixture-account", Provider: constant.GoogleUltra, Attributes: map[string]string{"base_url": srv.URL}, Metadata: map[string]any{"access_token": "fixture-token"}}
			ctx := usage.WithAPIKey(context.Background(), "fixture-caller")
			first := []byte(`{"model":"gemini-4-neon","store":false,"include":["reasoning.encrypted_content"],"prompt_cache_key":"fixture-cache","input":[{"role":"user","content":"fixture"}],"tools":[{"type":"function","name":"title","parameters":{"type":"object"}}]}`)
			second := []byte(`{"model":"gemini-4-neon","store":false,"include":["reasoning.encrypted_content"],"prompt_cache_key":"fixture-cache","input":[{"role":"user","content":"fixture"},{"type":"function_call","call_id":"call_fixture","name":"title","arguments":"{\"b\":2,\"a\":1}"},{"type":"function_call_output","call_id":"call_fixture","output":"ok"}],"tools":[{"type":"function","name":"title","parameters":{"type":"object"}}]}`)
			run := func(payload []byte, stream bool, executionID string) (string, error) {
				req := cliproxyexecutor.Request{Model: "gemini-4-neon", Payload: payload}
				opts := cliproxyexecutor.Options{
					SourceFormat:    sdktranslator.FormatOpenAIResponse,
					OriginalRequest: payload,
					Headers:         http.Header{"Session-Id": {"fixture-session"}, "X-Client-Request-Id": {executionID}},
					Metadata:        map[string]any{cliproxyexecutor.ExecutionSessionMetadataKey: executionID},
				}
				if !stream {
					res, err := exec.Execute(ctx, auth, req, opts)
					return string(res.Payload), err
				}
				res, err := exec.ExecuteStream(ctx, auth, req, opts)
				if err != nil {
					return "", err
				}
				var result strings.Builder
				var streamErr error
				for chunk := range res.Chunks {
					result.Write(chunk.Payload)
					if chunk.Err != nil {
						streamErr = chunk.Err
					}
				}
				return result.String(), streamErr
			}
			out, errFirst := run(first, tc.firstStream, "fixture-connection-one")
			if (errFirst != nil) != tc.truncate {
				t.Fatal("unexpected first request outcome")
			}
			if !tc.truncate && !strings.Contains(out, sig) {
				t.Fatal("first response did not expose the reasoning signature")
			}
			<-bodies
			if _, errSecond := run(second, tc.secondStream, "fixture-connection-two"); errSecond != nil {
				t.Fatal("follow-up request failed")
			}
			body := <-bodies
			if tc.truncate || tc.modelOverride {
				if ojson.GetBytesNoCopy(body, "input.1.type").String() != "function_call" {
					t.Fatal("unsafe response unexpectedly populated replay cache")
				}
				if tc.modelOverride && ojson.GetBytesNoCopy(body, "model").String() != "gemini-4-hydrogen" {
					t.Fatal("payload model override did not apply")
				}
				return
			}
			if ojson.GetBytesNoCopy(body, "input.1.type").String() != "thought" || ojson.GetBytesNoCopy(body, "input.1.summary.0.text").String() != "synthetic summary" {
				t.Fatal("missing restored thought before tool call")
			}
			if tc.filter {
				if ojson.GetBytesNoCopy(body, "input.1.signature").Exists() {
					t.Fatal("payload filter did not win over restored signature")
				}
			} else if ojson.GetBytesNoCopy(body, "input.1.signature").String() != sig {
				t.Fatal("restored signature did not match")
			}
			if ojson.GetBytesNoCopy(body, "input.2.id").String() != "call_fixture" || ojson.GetBytesNoCopy(body, "input.3.call_id").String() != "call_fixture" {
				t.Fatal("tool call/result order or identity changed")
			}
		})
	}
}
