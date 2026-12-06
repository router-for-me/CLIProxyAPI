package executor

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	tr "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const copilotCodexResponsesToolSchemaPayload = `{
	"model": "copilot/gpt-6-astra",
	"tools": [
		{
			"type": "function",
			"name": "exec_command",
			"parameters": {
				"type": "object",
				"properties": {
					"yield_time_ms": {"type": "number"},
					"unrelated_num": {"type": "number"}
				}
			}
		},
		{
			"type": "namespace",
			"name": "collaboration",
			"tools": [
				{
					"type": "function",
					"name": "wait_agent",
					"parameters": {
						"type": "object",
						"properties": {
							"timeout_ms": {"type": "number"}
						}
					}
				}
			]
		}
	],
	"input": [
		{
			"type": "additional_tools",
			"role": "developer",
			"tools": [
				{
					"type": "namespace",
					"name": "collaboration",
					"tools": [
						{
							"type": "function",
							"name": "wait_agent",
							"parameters": {
								"type": "object",
								"properties": {
									"timeout_ms": {"type": "number"}
								},
								"additionalProperties": false
							}
						}
					]
				},
				{
					"type": "namespace",
					"name": "functions",
					"tools": [
						{
							"type": "function",
							"name": "wait",
							"parameters": {
								"type": "object",
								"properties": {
									"yield_time_ms": {"type": "number"},
									"max_tokens": {"type": "number"}
								}
							}
						}
					]
				}
			]
		},
		{
			"type": "message",
			"role": "user",
			"content": [{"type": "input_text", "text": "hello"}]
		}
	]
}`

func assertCopilotResponsesToolSchemaTypes(t *testing.T, body []byte, wantTargetType string) {
	t.Helper()
	checks := []struct {
		label string
		path  string
		want  string
	}{
		{
			label: "input additional_tools collaboration.wait_agent.timeout_ms",
			path:  `input.#(type=="additional_tools").tools.#(name=="collaboration").tools.#(name=="wait_agent").parameters.properties.timeout_ms.type`,
			want:  wantTargetType,
		},
		{
			label: "input additional_tools functions.wait.yield_time_ms",
			path:  `input.#(type=="additional_tools").tools.#(name=="functions").tools.#(name=="wait").parameters.properties.yield_time_ms.type`,
			want:  wantTargetType,
		},
		{
			label: "input additional_tools functions.wait.max_tokens",
			path:  `input.#(type=="additional_tools").tools.#(name=="functions").tools.#(name=="wait").parameters.properties.max_tokens.type`,
			want:  wantTargetType,
		},
		{
			label: "top-level tools collaboration.wait_agent.timeout_ms",
			path:  `tools.#(name=="collaboration").tools.#(name=="wait_agent").parameters.properties.timeout_ms.type`,
			want:  wantTargetType,
		},
		{
			label: "top-level tools exec_command.yield_time_ms",
			path:  `tools.#(name=="exec_command").parameters.properties.yield_time_ms.type`,
			want:  wantTargetType,
		},
		{
			label: "top-level tools exec_command.unrelated_num",
			path:  `tools.#(name=="exec_command").parameters.properties.unrelated_num.type`,
			want:  "number",
		},
	}
	for _, check := range checks {
		if got := ojson.GetBytesNoCopy(body, check.path).String(); got != check.want {
			t.Errorf("%s type = %q, want %q; body=%s", check.label, got, check.want, body)
		}
	}
}

func TestCopilotExecutor_PreservesOpenAIResponsesToolNumberTypesForCodex(t *testing.T) {
	codexHeaders := http.Header{"User-Agent": {"codex_cli_rs/0.171.0-alpha.13.2"}}

	for _, model := range []string{"gpt-6-astra", "gpt-5.6-sol", "gpt-6.2-astra", "gpt-5.3-codex"} {
		t.Run(model, func(t *testing.T) {
			cfg := &config.Config{}
			cfg.Payload.Override = []config.PayloadRule{{
				Models: []config.PayloadModelRule{{Name: copilot.ModelPrefix + model}},
				Params: map[string]any{"max_output_tokens": 256},
			}}
			exec := NewCopilotExecutor(cfg)
			auth := copilotTestAuth(t, "acc-"+model, model, copilot.Responses)

			// 1. Non-streaming Execute
			var gotNonStream []byte
			nonStreamCtx := context.WithValue(t.Context(), "cliproxy.roundtripper", roundTripFunc(func(r *http.Request) (*http.Response, error) {
				var errRead error
				gotNonStream, errRead = io.ReadAll(r.Body)
				if errRead != nil {
					return nil, errRead
				}
				reply := fmt.Sprintf(`{"id":"resp_1","object":"response","status":"completed","model":%q,"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}]}`, model)
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(reply)), Request: r}, nil
			}))
			req := cliproxyexecutor.Request{
				Model:   copilot.ModelPrefix + model,
				Payload: []byte(copilotCodexResponsesToolSchemaPayload),
			}
			opts := cliproxyexecutor.Options{
				SourceFormat: tr.FormatOpenAIResponse,
				Headers:      codexHeaders.Clone(),
			}
			if _, errExec := exec.Execute(nonStreamCtx, auth, req, opts); errExec != nil {
				t.Fatalf("Execute(%s) error = %v", model, errExec)
			}
			assertCopilotResponsesToolSchemaTypes(t, gotNonStream, "number")
			if gotMax := ojson.GetBytesNoCopy(gotNonStream, "max_output_tokens").Int(); gotMax != 256 {
				t.Errorf("sourceModelIDs payload override max_output_tokens = %d, want 256; body=%s", gotMax, gotNonStream)
			}

			// 2. Streaming ExecuteStream
			var gotStream []byte
			streamCtx := context.WithValue(t.Context(), "cliproxy.roundtripper", roundTripFunc(func(r *http.Request) (*http.Response, error) {
				var errRead error
				gotStream, errRead = io.ReadAll(r.Body)
				if errRead != nil {
					return nil, errRead
				}
				sse := fmt.Sprintf("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_2\",\"status\":\"completed\",\"model\":%q,\"output\":[]}}\n\n", model)
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(sse)), Request: r}, nil
			}))
			streamRes, errStream := exec.ExecuteStream(streamCtx, auth, req, cliproxyexecutor.Options{
				SourceFormat: tr.FormatOpenAIResponse,
				Headers:      codexHeaders.Clone(),
				Stream:       true,
			})
			if errStream != nil {
				t.Fatalf("ExecuteStream(%s) error = %v", model, errStream)
			}
			for chunk := range streamRes.Chunks {
				if chunk.Err != nil {
					t.Fatalf("ExecuteStream(%s) chunk error = %v", model, chunk.Err)
				}
			}
			assertCopilotResponsesToolSchemaTypes(t, gotStream, "number")

			// 3. Cross-protocol Chat -> Responses for OpenAI model with Codex UA
			chatPayload := []byte(`{
				"model": "copilot/` + model + `",
				"messages": [{"role": "user", "content": "hello"}],
				"tools": [{
					"type": "function",
					"function": {
						"name": "exec_command",
						"parameters": {
							"type": "object",
							"properties": {
								"yield_time_ms": {"type": "number"}
							}
						}
					}
				}]
			}`)
			preparedChat, errPrepare := exec.prepare(t.Context(), auth, cliproxyexecutor.Request{
				Model:   copilot.ModelPrefix + model,
				Payload: chatPayload,
			}, cliproxyexecutor.Options{
				SourceFormat: tr.FormatOpenAI,
				Headers:      codexHeaders.Clone(),
			}, false, false)
			if errPrepare != nil {
				t.Fatalf("prepare(chat->responses, %s) error = %v", model, errPrepare)
			}
			if gotType := ojson.GetBytesNoCopy(preparedChat.body, `tools.#(name=="exec_command").parameters.properties.yield_time_ms.type`).String(); gotType != "number" {
				t.Errorf("chat->responses (%s) exec_command.yield_time_ms type = %q, want number; body=%s", model, gotType, preparedChat.body)
			}
		})
	}
}

func TestCopilotExecutor_NormalizesNonOpenAIModelsToolIntegerTypesForCodex(t *testing.T) {
	codexHeaders := http.Header{"User-Agent": {"codex_cli_rs/0.171.0-alpha.13.2"}}

	t.Run("mai-code responses retains integer normalization", func(t *testing.T) {
		for _, model := range []string{"mai-code-2", "mai-code-1.1-flash", "mai-code-2-flash"} {
			t.Run(model, func(t *testing.T) {
				exec := NewCopilotExecutor(&config.Config{})
				auth := copilotTestAuth(t, "acc-"+model, model, copilot.Responses)
				prepared, errPrepare := exec.prepare(t.Context(), auth, cliproxyexecutor.Request{
					Model:   copilot.ModelPrefix + model,
					Payload: []byte(copilotCodexResponsesToolSchemaPayload),
				}, cliproxyexecutor.Options{
					SourceFormat: tr.FormatOpenAIResponse,
					Headers:      codexHeaders.Clone(),
				}, false, false)
				if errPrepare != nil {
					t.Fatalf("prepare(%s) error = %v", model, errPrepare)
				}
				assertCopilotResponsesToolSchemaTypes(t, prepared.body, "integer")
			})
		}

		t.Run("chat->responses mai-code-2 retains integer normalization", func(t *testing.T) {
			exec := NewCopilotExecutor(&config.Config{})
			auth := copilotTestAuth(t, "acc-mai-chat", "mai-code-2", copilot.Responses)
			chatPayload := []byte(`{
				"model": "copilot/mai-code-2",
				"messages": [{"role": "user", "content": "hello"}],
				"tools": [{
					"type": "function",
					"function": {
						"name": "exec_command",
						"parameters": {
							"type": "object",
							"properties": {
								"yield_time_ms": {"type": "number"}
							}
						}
					}
				}]
			}`)
			prepared, errPrepare := exec.prepare(t.Context(), auth, cliproxyexecutor.Request{
				Model:   "copilot/mai-code-2",
				Payload: chatPayload,
			}, cliproxyexecutor.Options{
				SourceFormat: tr.FormatOpenAI,
				Headers:      codexHeaders.Clone(),
			}, false, false)
			if errPrepare != nil {
				t.Fatalf("prepare(chat->mai-code-2) error = %v", errPrepare)
			}
			if gotType := ojson.GetBytesNoCopy(prepared.body, `tools.#(name=="exec_command").parameters.properties.yield_time_ms.type`).String(); gotType != "integer" {
				t.Errorf("chat->responses (mai-code-2) exec_command.yield_time_ms type = %q, want integer; body=%s", gotType, prepared.body)
			}
		})
	})

	t.Run("grok responses retains integer normalization", func(t *testing.T) {
		exec := NewCopilotExecutor(&config.Config{})
		auth := copilotTestAuth(t, "acc-grok", "grok-4.7", copilot.Responses)
		prepared, errPrepare := exec.prepare(t.Context(), auth, cliproxyexecutor.Request{
			Model:   "copilot/grok-4.7",
			Payload: []byte(copilotCodexResponsesToolSchemaPayload),
		}, cliproxyexecutor.Options{
			SourceFormat: tr.FormatOpenAIResponse,
			Headers:      codexHeaders.Clone(),
		}, false, false)
		if errPrepare != nil {
			t.Fatalf("prepare(grok-4.7) error = %v", errPrepare)
		}
		if gotType := ojson.GetBytesNoCopy(prepared.body, `tools.#(name=="exec_command").parameters.properties.yield_time_ms.type`).String(); gotType != "integer" {
			t.Errorf("grok-4.7 exec_command.yield_time_ms type = %q, want integer; body=%s", gotType, prepared.body)
		}
		if gotType := ojson.GetBytesNoCopy(prepared.body, `tools.#(name=="collaboration-wait_agent").parameters.properties.timeout_ms.type`).String(); gotType != "integer" {
			t.Errorf("grok-4.7 collaboration-wait_agent.timeout_ms type = %q, want integer; body=%s", gotType, prepared.body)
		}
		if gotType := ojson.GetBytesNoCopy(prepared.body, `tools.#(name=="functions-wait").parameters.properties.yield_time_ms.type`).String(); gotType != "integer" {
			t.Errorf("grok-4.7 functions-wait.yield_time_ms type = %q, want integer; body=%s", gotType, prepared.body)
		}
		if gotType := ojson.GetBytesNoCopy(prepared.body, `tools.#(name=="functions-wait").parameters.properties.max_tokens.type`).String(); gotType != "integer" {
			t.Errorf("grok-4.7 functions-wait.max_tokens type = %q, want integer; body=%s", gotType, prepared.body)
		}
	})

	t.Run("claude messages retains integer normalization", func(t *testing.T) {
		exec := NewCopilotExecutor(&config.Config{})
		auth := copilotTestAuth(t, "acc-claude", "claude-sonnet-5.5", copilot.Messages)
		prepared, errPrepare := exec.prepare(t.Context(), auth, cliproxyexecutor.Request{
			Model:   "copilot/claude-sonnet-5.5",
			Payload: []byte(copilotCodexResponsesToolSchemaPayload),
		}, cliproxyexecutor.Options{
			SourceFormat: tr.FormatOpenAIResponse,
			Headers:      codexHeaders.Clone(),
		}, false, false)
		if errPrepare != nil {
			t.Fatalf("prepare(claude-sonnet-5.5) error = %v", errPrepare)
		}
		if gotType := ojson.GetBytesNoCopy(prepared.body, `tools.#(name=="exec_command").input_schema.properties.yield_time_ms.type`).String(); gotType != "integer" {
			t.Errorf("claude-sonnet-5.5 exec_command.yield_time_ms type = %q, want integer; body=%s", gotType, prepared.body)
		}
	})

	t.Run("gemini and kimi chat retain integer normalization", func(t *testing.T) {
		for _, model := range []string{"gemini-4-neon", "kimi-k3"} {
			t.Run(model, func(t *testing.T) {
				exec := NewCopilotExecutor(&config.Config{})
				auth := copilotTestAuth(t, "acc-"+model, model, copilot.Chat)
				prepared, errPrepare := exec.prepare(t.Context(), auth, cliproxyexecutor.Request{
					Model:   copilot.ModelPrefix + model,
					Payload: []byte(copilotCodexResponsesToolSchemaPayload),
				}, cliproxyexecutor.Options{
					SourceFormat: tr.FormatOpenAIResponse,
					Headers:      codexHeaders.Clone(),
				}, false, false)
				if errPrepare != nil {
					t.Fatalf("prepare(%s) error = %v", model, errPrepare)
				}
				if gotType := ojson.GetBytesNoCopy(prepared.body, `tools.#(function.name=="exec_command").function.parameters.properties.yield_time_ms.type`).String(); gotType != "integer" {
					t.Errorf("%s exec_command.yield_time_ms type = %q, want integer; body=%s", model, gotType, prepared.body)
				}
			})
		}
	})
}

func TestCopilotExecutor_FusionToolIntegerNormalizationMatchesSelectedModel(t *testing.T) {
	codexHeaders := http.Header{
		"User-Agent":      {"codex_cli_rs/0.171.0-alpha.13.2"},
		"X-Session-Id":    {"fusion-session"},
		"Idempotency-Key": {"fusion-turn-1"},
	}

	cases := []struct {
		name          string
		selectedModel string
		wantType      string
	}{
		{name: "selected gpt-6-astra preserves number", selectedModel: "gpt-6-astra", wantType: "number"},
		{name: "selected mai-code-1.1-flash normalizes to integer", selectedModel: "mai-code-1.1-flash", wantType: "integer"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var meta copilot.AutoMetadata
			if errUnmarshal := json.Unmarshal([]byte(`{"default_tier":"balance","tiers":[{"id":"balance","status":{"enabled":true}}]}`), &meta); errUnmarshal != nil {
				t.Fatal(errUnmarshal)
			}
			auth := copilotTestAuth(t, t.Name(), tc.selectedModel, copilot.Responses)
			auth.CopilotCatalog = auth.CopilotCatalog.WithAuto(meta)
			expires := time.Now().Add(time.Hour).Unix()

			var gotInferenceBody []byte
			ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/auto":
					reply := fmt.Sprintf(`{"selected_model":{"id":%q,"supported_endpoints":["/responses"]},"session_token":"session-token-123456","expires_at":%d}`, tc.selectedModel, expires)
					return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(reply)), Request: r}, nil
				case copilot.Responses:
					var errRead error
					gotInferenceBody, errRead = io.ReadAll(r.Body)
					if errRead != nil {
						return nil, errRead
					}
					reply := fmt.Sprintf(`{"id":"resp_fusion","object":"response","status":"completed","model":%q,"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}]}`, tc.selectedModel)
					return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(reply)), Request: r}, nil
				default:
					return nil, fmt.Errorf("unexpected endpoint %s", r.URL.Path)
				}
			}))

			exec := NewCopilotExecutor(&config.Config{})
			req := cliproxyexecutor.Request{
				Model:   copilot.FusionStandardModel,
				Payload: []byte(copilotCodexResponsesToolSchemaPayload),
			}
			opts := cliproxyexecutor.Options{
				SourceFormat: tr.FormatOpenAIResponse,
				Headers:      codexHeaders.Clone(),
			}
			if _, errExec := exec.Execute(ctx, auth, req, opts); errExec != nil {
				t.Fatalf("Execute(Fusion -> %s) error = %v", tc.selectedModel, errExec)
			}
			assertCopilotResponsesToolSchemaTypes(t, gotInferenceBody, tc.wantType)
		})
	}
}

func TestCopilotExecutor_FusionContinuationPreservesOriginalToolSchemaAcrossModelSwitch(t *testing.T) {
	var meta copilot.AutoMetadata
	if errUnmarshal := json.Unmarshal([]byte(`{"default_tier":"balance","tiers":[{"id":"balance","status":{"enabled":true}}]}`), &meta); errUnmarshal != nil {
		t.Fatal(errUnmarshal)
	}

	cases := []struct {
		name       string
		turn1Model string
		turn2Model string
		wantTurn1  string
		wantTurn2  string
		grokTurn1  bool
	}{
		{
			name:       "mai-code to gpt-6-astra replays original number schema",
			turn1Model: "mai-code-1.1-flash",
			turn2Model: "gpt-6-astra",
			wantTurn1:  "integer",
			wantTurn2:  "number",
		},
		{
			name:       "grok-4.7 to gpt-6-astra replays original number schema",
			turn1Model: "grok-4.7",
			turn2Model: "gpt-6-astra",
			wantTurn1:  "integer",
			wantTurn2:  "number",
			grokTurn1:  true,
		},
		{
			name:       "gpt-6-astra to mai-code normalizes replayed additional_tools to integer",
			turn1Model: "gpt-6-astra",
			turn2Model: "mai-code-1.1-flash",
			wantTurn1:  "number",
			wantTurn2:  "integer",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			models := []copilot.Model{
				{ID: tc.turn1Model, Endpoints: []string{copilot.Responses}},
				{ID: tc.turn2Model, Endpoints: []string{copilot.Responses}},
			}
			auth := &cliproxyauth.Auth{
				ID:       t.Name(),
				Provider: copilot.Provider,
				Metadata: map[string]any{
					"access_token": "test-credential",
					"base_url":     "https://api.individual.githubcopilot.com",
				},
				CopilotCatalog: copilot.NewCatalog(models, time.Now()).WithAuto(meta),
			}
			expires := time.Now().Add(time.Hour).Unix()

			autoCalls := 0
			var gotBodies [][]byte
			ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/auto":
					autoCalls++
					selected := tc.turn1Model
					if autoCalls > 1 {
						selected = tc.turn2Model
					}
					reply := fmt.Sprintf(`{"selected_model":{"id":%q,"supported_endpoints":["/responses"]},"session_token":"session-token-%d","expires_at":%d,"hydra_rl_multi_turn":{"state_token":"rl-state-%d","skip_turns":0}}`, selected, autoCalls, expires, autoCalls)
					return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(reply)), Request: r}, nil
				case copilot.Responses:
					body, errRead := io.ReadAll(r.Body)
					if errRead != nil {
						return nil, errRead
					}
					gotBodies = append(gotBodies, body)
					turn := len(gotBodies)
					selected := tc.turn1Model
					if turn > 1 {
						selected = tc.turn2Model
					}
					reply := fmt.Sprintf(`{"id":"resp_turn_%d","object":"response","status":"completed","model":%q,"output":[{"id":"msg_%d","type":"message","role":"assistant","content":[{"type":"output_text","text":"ok %d"}]}]}`, turn, selected, turn, turn)
					return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(reply)), Request: r}, nil
				default:
					return nil, fmt.Errorf("unexpected endpoint %s", r.URL.Path)
				}
			}))

			exec := NewCopilotExecutor(&config.Config{})
			turn1Headers := http.Header{
				"User-Agent":      {"codex_cli_rs/0.171.0-alpha.13.2"},
				"X-Session-Id":    {"fusion-switch-" + tc.turn1Model + "-" + tc.turn2Model},
				"Idempotency-Key": {"fusion-turn-1"},
			}
			if _, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
				Model:   copilot.FusionStandardModel,
				Payload: []byte(copilotCodexResponsesToolSchemaPayload),
			}, cliproxyexecutor.Options{
				SourceFormat: tr.FormatOpenAIResponse,
				Headers:      turn1Headers,
			}); errExec != nil {
				t.Fatalf("Turn 1 Execute error = %v", errExec)
			}

			turn2Payload := []byte(`{
				"model": "copilot/fusion-standard",
				"previous_response_id": "resp_turn_1",
				"tools": [
					{
						"type": "function",
						"name": "exec_command",
						"parameters": {
							"type": "object",
							"properties": {
								"yield_time_ms": {"type": "number"},
								"unrelated_num": {"type": "number"}
							}
						}
					},
					{
						"type": "namespace",
						"name": "collaboration",
						"tools": [
							{
								"type": "function",
								"name": "wait_agent",
								"parameters": {
									"type": "object",
									"properties": {
										"timeout_ms": {"type": "number"}
									}
								}
							}
						]
					}
				],
				"input": [
					{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "follow up"}]}
				]
			}`)
			turn2Headers := http.Header{
				"User-Agent":      {"codex_cli_rs/0.171.0-alpha.13.2"},
				"X-Session-Id":    {"fusion-switch-" + tc.turn1Model + "-" + tc.turn2Model},
				"Idempotency-Key": {"fusion-turn-2"},
			}
			if _, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
				Model:   copilot.FusionStandardModel,
				Payload: turn2Payload,
			}, cliproxyexecutor.Options{
				SourceFormat: tr.FormatOpenAIResponse,
				Headers:      turn2Headers,
			}); errExec != nil {
				t.Fatalf("Turn 2 Execute error = %v", errExec)
			}

			if len(gotBodies) != 2 {
				t.Fatalf("got %d inference bodies, want 2", len(gotBodies))
			}
			if tc.grokTurn1 {
				if got := ojson.GetBytesNoCopy(gotBodies[0], `tools.#(name=="collaboration-wait_agent").parameters.properties.timeout_ms.type`).String(); got != tc.wantTurn1 {
					t.Errorf("Turn 1 grok collaboration-wait_agent.timeout_ms type = %q, want %q; body=%s", got, tc.wantTurn1, gotBodies[0])
				}
			} else {
				assertCopilotResponsesToolSchemaTypes(t, gotBodies[0], tc.wantTurn1)
			}
			if gotModel := ojson.GetBytesNoCopy(gotBodies[1], "model").String(); gotModel != tc.turn2Model {
				t.Fatalf("Turn 2 model = %q, want %q", gotModel, tc.turn2Model)
			}
			if ojson.GetBytesNoCopy(gotBodies[1], "previous_response_id").Exists() {
				t.Fatalf("Turn 2 should have expanded previous_response_id; body=%s", gotBodies[1])
			}
			assertCopilotResponsesToolSchemaTypes(t, gotBodies[1], tc.wantTurn2)
		})
	}
}

func TestCopilotExecutor_FixedRoutePayloadModelRewriteAlignsCodexToolIntegerNormalization(t *testing.T) {
	codexHeaders := http.Header{"User-Agent": {"codex_cli_rs/0.171.0-alpha.13.2"}}

	cases := []struct {
		name      string
		baseModel string
		payload   config.PayloadConfig
		wantModel string
		wantType  string
	}{
		{
			name:      "override gpt-6-astra to mai-code-2 normalizes to integer",
			baseModel: "gpt-6-astra",
			payload: config.PayloadConfig{
				Override: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{Name: "copilot/gpt-6-astra"}},
					Params: map[string]any{"model": "mai-code-2"},
				}},
			},
			wantModel: "mai-code-2",
			wantType:  "integer",
		},
		{
			name:      "override mai-code-2 to gpt-6-astra preserves number",
			baseModel: "mai-code-2",
			payload: config.PayloadConfig{
				Override: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{Name: "copilot/mai-code-2"}},
					Params: map[string]any{"model": "gpt-6-astra"},
				}},
			},
			wantModel: "gpt-6-astra",
			wantType:  "number",
		},
		{
			name:      "replace gpt-6-astra with mai-code-2 normalizes to integer",
			baseModel: "gpt-6-astra",
			payload: config.PayloadConfig{
				Replace: []config.PayloadReplaceRule{{
					Models:       []config.PayloadModelRule{{Name: "gpt-6-astra"}},
					Target:       config.PayloadReplaceTarget{Paths: []string{"model"}},
					Replacements: []config.PayloadReplacement{{"gpt-6-astra": "mai-code-2"}},
				}},
			},
			wantModel: "mai-code-2",
			wantType:  "integer",
		},
		{
			name:      "replace mai-code-2 with gpt-6-astra preserves number",
			baseModel: "mai-code-2",
			payload: config.PayloadConfig{
				Replace: []config.PayloadReplaceRule{{
					Models:       []config.PayloadModelRule{{Name: "mai-code-2"}},
					Target:       config.PayloadReplaceTarget{Paths: []string{"model"}},
					Replacements: []config.PayloadReplacement{{"mai-code-2": "gpt-6-astra"}},
				}},
			},
			wantModel: "gpt-6-astra",
			wantType:  "number",
		},
		{
			name:      "wildcard replace mai-code-2 with gpt-6-astra preserves number",
			baseModel: "mai-code-2",
			payload: config.PayloadConfig{
				Replace: []config.PayloadReplaceRule{{
					Models:       []config.PayloadModelRule{{Name: "mai-code-2"}},
					Target:       config.PayloadReplaceTarget{Paths: []string{"mod*"}},
					Replacements: []config.PayloadReplacement{{"mai-code-2": "gpt-6-astra"}},
				}},
			},
			wantModel: "gpt-6-astra",
			wantType:  "number",
		},
		{
			name:      "wildcard replace gpt-6-astra with mai-code-2 normalizes to integer",
			baseModel: "gpt-6-astra",
			payload: config.PayloadConfig{
				Replace: []config.PayloadReplaceRule{{
					Models:       []config.PayloadModelRule{{Name: "gpt-6-astra"}},
					Target:       config.PayloadReplaceTarget{Paths: []string{"mod*"}},
					Replacements: []config.PayloadReplacement{{"gpt-6-astra": "mai-code-2"}},
				}},
			},
			wantModel: "mai-code-2",
			wantType:  "integer",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{Payload: tc.payload}
			exec := NewCopilotExecutor(cfg)
			auth := copilotTestAuth(t, t.Name(), tc.baseModel, copilot.Responses)
			before := helps.PayloadConfigEvaluationCount()
			prepared, errPrepare := exec.prepare(t.Context(), auth, cliproxyexecutor.Request{
				Model:   copilot.ModelPrefix + tc.baseModel,
				Payload: []byte(copilotCodexResponsesToolSchemaPayload),
			}, cliproxyexecutor.Options{
				SourceFormat: tr.FormatOpenAIResponse,
				Headers:      codexHeaders.Clone(),
			}, false, false)
			if errPrepare != nil {
				t.Fatalf("prepare error = %v", errPrepare)
			}
			if got := helps.PayloadConfigEvaluationCount(); got != before+1 {
				t.Fatalf("PayloadConfigEvaluationCount delta = %d, want 1", got-before)
			}
			if gotModel := ojson.GetBytesNoCopy(prepared.body, "model").String(); gotModel != tc.wantModel {
				t.Fatalf("model = %q, want %q", gotModel, tc.wantModel)
			}
			assertCopilotResponsesToolSchemaTypes(t, prepared.body, tc.wantType)
		})
	}

	t.Run("model rewrite gpt to mai preserves explicit user schema override across filter index shift", func(t *testing.T) {
		cfg := &config.Config{
			Payload: config.PayloadConfig{
				Override: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{Name: "copilot/gpt-6-astra"}},
					Params: map[string]any{
						"model": "mai-code-2",
						"tools.1.tools.0.parameters.properties.timeout_ms.type": "number",
					},
				}},
				Filter: []config.PayloadFilterRule{{
					Models: []config.PayloadModelRule{{Name: "copilot/gpt-6-astra"}},
					Params: []string{"tools.0"},
				}},
			},
		}
		exec := NewCopilotExecutor(cfg)
		auth := copilotTestAuth(t, t.Name(), "gpt-6-astra", copilot.Responses)
		before := helps.PayloadConfigEvaluationCount()
		prepared, errPrepare := exec.prepare(t.Context(), auth, cliproxyexecutor.Request{
			Model:   "copilot/gpt-6-astra",
			Payload: []byte(copilotCodexResponsesToolSchemaPayload),
		}, cliproxyexecutor.Options{
			SourceFormat: tr.FormatOpenAIResponse,
			Headers:      codexHeaders.Clone(),
		}, false, false)
		if errPrepare != nil {
			t.Fatalf("prepare error = %v", errPrepare)
		}
		if got := helps.PayloadConfigEvaluationCount(); got != before+1 {
			t.Fatalf("PayloadConfigEvaluationCount delta = %d, want 1", got-before)
		}
		if gotModel := ojson.GetBytesNoCopy(prepared.body, "model").String(); gotModel != "mai-code-2" {
			t.Fatalf("model = %q, want mai-code-2", gotModel)
		}
		// Explicitly overridden top-level collaboration.wait_agent.timeout_ms must stay "number"
		// even after tools.0 (exec_command) was filtered out and shifted its index to tools.0.
		if got := ojson.GetBytesNoCopy(prepared.body, `tools.#(name=="collaboration").tools.#(name=="wait_agent").parameters.properties.timeout_ms.type`).String(); got != "number" {
			t.Errorf("explicitly overridden top-level timeout_ms type = %q, want number; body=%s", got, prepared.body)
		}
		// Untouched additional_tools fields must still normalize to "integer" for mai-code-2.
		if got := ojson.GetBytesNoCopy(prepared.body, `input.#(type=="additional_tools").tools.#(name=="collaboration").tools.#(name=="wait_agent").parameters.properties.timeout_ms.type`).String(); got != "integer" {
			t.Errorf("untouched additional_tools timeout_ms type = %q, want integer; body=%s", got, prepared.body)
		}
	})

	t.Run("model rewrite mai to gpt preserves explicit user schema override", func(t *testing.T) {
		cfg := &config.Config{
			Payload: config.PayloadConfig{
				Override: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{Name: "copilot/mai-code-2"}},
					Params: map[string]any{
						"model": "gpt-6-astra",
						"tools.0.parameters.properties.yield_time_ms.type": "integer",
					},
				}},
			},
		}
		exec := NewCopilotExecutor(cfg)
		auth := copilotTestAuth(t, t.Name(), "mai-code-2", copilot.Responses)
		prepared, errPrepare := exec.prepare(t.Context(), auth, cliproxyexecutor.Request{
			Model:   "copilot/mai-code-2",
			Payload: []byte(copilotCodexResponsesToolSchemaPayload),
		}, cliproxyexecutor.Options{
			SourceFormat: tr.FormatOpenAIResponse,
			Headers:      codexHeaders.Clone(),
		}, false, false)
		if errPrepare != nil {
			t.Fatalf("prepare error = %v", errPrepare)
		}
		if got := ojson.GetBytesNoCopy(prepared.body, `tools.#(name=="exec_command").parameters.properties.yield_time_ms.type`).String(); got != "integer" {
			t.Errorf("explicitly overridden yield_time_ms type = %q, want integer; body=%s", got, prepared.body)
		}
		if got := ojson.GetBytesNoCopy(prepared.body, `input.#(type=="additional_tools").tools.#(name=="collaboration").tools.#(name=="wait_agent").parameters.properties.timeout_ms.type`).String(); got != "number" {
			t.Errorf("untouched additional_tools timeout_ms type = %q, want number; body=%s", got, prepared.body)
		}
	})

	t.Run("fixed grok-4.7 rewritten to gpt-6-astra preserves number on all flattened tools", func(t *testing.T) {
		grokCases := []struct {
			name    string
			payload config.PayloadConfig
		}{
			{
				name: "override model",
				payload: config.PayloadConfig{
					Override: []config.PayloadRule{{
						Models: []config.PayloadModelRule{{Name: "copilot/grok-4.7"}},
						Params: map[string]any{"model": "gpt-6-astra"},
					}},
				},
			},
			{
				name: "wildcard replace mod*",
				payload: config.PayloadConfig{
					Replace: []config.PayloadReplaceRule{{
						Models:       []config.PayloadModelRule{{Name: "grok-4.7"}},
						Target:       config.PayloadReplaceTarget{Paths: []string{"mod*"}},
						Replacements: []config.PayloadReplacement{{"grok-4.7": "gpt-6-astra"}},
					}},
				},
			},
		}
		for _, gc := range grokCases {
			t.Run(gc.name, func(t *testing.T) {
				cfg := &config.Config{Payload: gc.payload}
				exec := NewCopilotExecutor(cfg)
				auth := copilotTestAuth(t, t.Name(), "grok-4.7", copilot.Responses)
				before := helps.PayloadConfigEvaluationCount()
				prepared, errPrepare := exec.prepare(t.Context(), auth, cliproxyexecutor.Request{
					Model:   "copilot/grok-4.7",
					Payload: []byte(copilotCodexResponsesToolSchemaPayload),
				}, cliproxyexecutor.Options{
					SourceFormat: tr.FormatOpenAIResponse,
					Headers:      codexHeaders.Clone(),
				}, false, false)
				if errPrepare != nil {
					t.Fatalf("prepare error = %v", errPrepare)
				}
				if got := helps.PayloadConfigEvaluationCount(); got != before+1 {
					t.Fatalf("PayloadConfigEvaluationCount delta = %d, want 1", got-before)
				}
				if gotModel := ojson.GetBytesNoCopy(prepared.body, "model").String(); gotModel != "gpt-6-astra" {
					t.Fatalf("model = %q, want gpt-6-astra", gotModel)
				}
				for _, path := range []string{
					`tools.#(name=="exec_command").parameters.properties.yield_time_ms.type`,
					`tools.#(name=="collaboration-wait_agent").parameters.properties.timeout_ms.type`,
					`tools.#(name=="functions-wait").parameters.properties.yield_time_ms.type`,
					`tools.#(name=="functions-wait").parameters.properties.max_tokens.type`,
				} {
					if got := ojson.GetBytesNoCopy(prepared.body, path).String(); got != "number" {
						t.Errorf("grok->gpt %s = %q, want number; body=%s", path, got, prepared.body)
					}
				}
			})
		}
	})

	t.Run("override gpt to mai allows Replace rule to rewrite normalized integer back to number", func(t *testing.T) {
		cfg := &config.Config{
			Payload: config.PayloadConfig{
				Override: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{Name: "copilot/gpt-6-astra"}},
					Params: map[string]any{"model": "mai-code-2"},
				}},
				Replace: []config.PayloadReplaceRule{{
					Models:       []config.PayloadModelRule{{Name: "copilot/gpt-6-astra"}},
					Target:       config.PayloadReplaceTarget{Paths: []string{"tools.0.parameters.properties.yield_time_ms.type"}},
					Replacements: []config.PayloadReplacement{{"integer": "number"}},
				}},
			},
		}
		exec := NewCopilotExecutor(cfg)
		auth := copilotTestAuth(t, t.Name(), "gpt-6-astra", copilot.Responses)
		before := helps.PayloadConfigEvaluationCount()
		prepared, errPrepare := exec.prepare(t.Context(), auth, cliproxyexecutor.Request{
			Model:   "copilot/gpt-6-astra",
			Payload: []byte(copilotCodexResponsesToolSchemaPayload),
		}, cliproxyexecutor.Options{
			SourceFormat: tr.FormatOpenAIResponse,
			Headers:      codexHeaders.Clone(),
		}, false, false)
		if errPrepare != nil {
			t.Fatalf("prepare error = %v", errPrepare)
		}
		if got := helps.PayloadConfigEvaluationCount(); got != before+1 {
			t.Fatalf("PayloadConfigEvaluationCount delta = %d, want 1", got-before)
		}
		if got := ojson.GetBytesNoCopy(prepared.body, `tools.#(name=="exec_command").parameters.properties.yield_time_ms.type`).String(); got != "number" {
			t.Errorf("Replace-restored exec_command.yield_time_ms type = %q, want number; body=%s", got, prepared.body)
		}
		if got := ojson.GetBytesNoCopy(prepared.body, `input.#(type=="additional_tools").tools.#(name=="collaboration").tools.#(name=="wait_agent").parameters.properties.timeout_ms.type`).String(); got != "integer" {
			t.Errorf("untouched additional_tools timeout_ms type = %q, want integer; body=%s", got, prepared.body)
		}
	})

	t.Run("wildcard replace gpt to mai followed by Replace rule rewrites normalized integer back to number", func(t *testing.T) {
		cfg := &config.Config{
			Payload: config.PayloadConfig{
				Replace: []config.PayloadReplaceRule{
					{
						Models:       []config.PayloadModelRule{{Name: "gpt-6-astra"}},
						Target:       config.PayloadReplaceTarget{Paths: []string{"mod*"}},
						Replacements: []config.PayloadReplacement{{"gpt-6-astra": "mai-code-2"}},
					},
					{
						Models:       []config.PayloadModelRule{{Name: "gpt-6-astra"}},
						Target:       config.PayloadReplaceTarget{Paths: []string{"tools.0.parameters.properties.yield_time_ms.type"}},
						Replacements: []config.PayloadReplacement{{"integer": "number"}},
					},
				},
			},
		}
		exec := NewCopilotExecutor(cfg)
		auth := copilotTestAuth(t, t.Name(), "gpt-6-astra", copilot.Responses)
		before := helps.PayloadConfigEvaluationCount()
		prepared, errPrepare := exec.prepare(t.Context(), auth, cliproxyexecutor.Request{
			Model:   "copilot/gpt-6-astra",
			Payload: []byte(copilotCodexResponsesToolSchemaPayload),
		}, cliproxyexecutor.Options{
			SourceFormat: tr.FormatOpenAIResponse,
			Headers:      codexHeaders.Clone(),
		}, false, false)
		if errPrepare != nil {
			t.Fatalf("prepare error = %v", errPrepare)
		}
		if got := helps.PayloadConfigEvaluationCount(); got != before+1 {
			t.Fatalf("PayloadConfigEvaluationCount delta = %d, want 1", got-before)
		}
		if got := ojson.GetBytesNoCopy(prepared.body, `tools.#(name=="exec_command").parameters.properties.yield_time_ms.type`).String(); got != "number" {
			t.Errorf("Replace-restored exec_command.yield_time_ms type = %q, want number; body=%s", got, prepared.body)
		}
		if got := ojson.GetBytesNoCopy(prepared.body, `input.#(type=="additional_tools").tools.#(name=="collaboration").tools.#(name=="wait_agent").parameters.properties.timeout_ms.type`).String(); got != "integer" {
			t.Errorf("untouched additional_tools timeout_ms type = %q, want integer; body=%s", got, prepared.body)
		}
	})

	t.Run("wildcard replace mai to gpt preserves explicit integer override and reverts untouched fields", func(t *testing.T) {
		cfg := &config.Config{
			Payload: config.PayloadConfig{
				Override: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{Name: "mai-code-2"}},
					Params: map[string]any{"tools.0.parameters.properties.yield_time_ms.type": "integer"},
				}},
				Replace: []config.PayloadReplaceRule{{
					Models:       []config.PayloadModelRule{{Name: "mai-code-2"}},
					Target:       config.PayloadReplaceTarget{Paths: []string{"mod*"}},
					Replacements: []config.PayloadReplacement{{"mai-code-2": "gpt-6-astra"}},
				}},
			},
		}
		exec := NewCopilotExecutor(cfg)
		auth := copilotTestAuth(t, t.Name(), "mai-code-2", copilot.Responses)
		prepared, errPrepare := exec.prepare(t.Context(), auth, cliproxyexecutor.Request{
			Model:   "copilot/mai-code-2",
			Payload: []byte(copilotCodexResponsesToolSchemaPayload),
		}, cliproxyexecutor.Options{
			SourceFormat: tr.FormatOpenAIResponse,
			Headers:      codexHeaders.Clone(),
		}, false, false)
		if errPrepare != nil {
			t.Fatalf("prepare error = %v", errPrepare)
		}
		if got := ojson.GetBytesNoCopy(prepared.body, `tools.#(name=="exec_command").parameters.properties.yield_time_ms.type`).String(); got != "integer" {
			t.Errorf("explicitly overridden yield_time_ms type = %q, want integer; body=%s", got, prepared.body)
		}
		if got := ojson.GetBytesNoCopy(prepared.body, `input.#(type=="additional_tools").tools.#(name=="collaboration").tools.#(name=="wait_agent").parameters.properties.timeout_ms.type`).String(); got != "number" {
			t.Errorf("untouched additional_tools timeout_ms type = %q, want number; body=%s", got, prepared.body)
		}
	})
}
