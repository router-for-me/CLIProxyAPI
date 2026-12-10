package auth

import (
	"errors"
	"net/http"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executionregistry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestIssue8963_NonAntigravitySignedHistoryAllowsSameProviderFailover(t *testing.T) {
	quotaReset := 2 * time.Minute
	rateLimitErr := &issue8943StatusError{
		code:       http.StatusTooManyRequests,
		msg:        `{"error":{"message":"Subscription quota exhausted","type":"rate_limit_error"}}`,
		retryAfter: &quotaReset,
	}

	cases := []struct {
		name         string
		provider     string
		model        string
		sourceFormat sdktranslator.Format
		payload      []byte
	}{
		{
			name:         "xai_openai_responses_encrypted_content",
			provider:     "xai",
			model:        "grok-4.6",
			sourceFormat: sdktranslator.FormatOpenAIResponse,
			payload:      []byte(`{"model":"grok-4.6","input":[{"type":"reasoning","encrypted_content":"enc-xai-turn1"},{"type":"message","role":"user","content":"continue"}]}`),
		},
		{
			name:         "claude_messages_thinking_signature",
			provider:     "claude",
			model:        "claude-sonnet-5-5",
			sourceFormat: sdktranslator.FormatClaude,
			payload:      []byte(`{"model":"claude-sonnet-5-5","messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"plan","signature":"sig-claude-turn1"}]},{"role":"user","content":"continue"}]}`),
		},
		{
			name:         "claude_messages_signed_and_nested_bound_signature",
			provider:     "claude",
			model:        "claude-sonnet-5-5",
			sourceFormat: sdktranslator.FormatClaude,
			payload:      []byte(`{"model":"claude-sonnet-5-5","messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"plan","signature":"sig-claude-turn1"}]},{"role":"user","content":[{"type":"tool_result","content":[{"type":"text","signature":"nested-tool-sig"}]}]}]}`),
		},
		{
			name:         "codex_openai_responses_encrypted_content",
			provider:     "codex",
			model:        "gpt-6.2-sol",
			sourceFormat: sdktranslator.FormatOpenAIResponse,
			payload:      []byte(`{"model":"gpt-6.2-sol","input":[{"type":"reasoning","encrypted_content":"enc-codex-turn1"},{"type":"message","role":"user","content":"continue"}]}`),
		},
		{
			name:         "openai_chat_reasoning_signature",
			provider:     "openai",
			model:        "gpt-6.2-sol",
			sourceFormat: sdktranslator.FormatOpenAI,
			payload:      []byte(`{"model":"gpt-6.2-sol","messages":[{"role":"assistant","reasoning_details":[{"signature":"sig-openai-turn1"}]},{"role":"user","content":"continue"}]}`),
		},
		{
			name:         "gemini_native_thought_signature",
			provider:     "gemini",
			model:        "gemini-4-neon",
			sourceFormat: sdktranslator.FormatGemini,
			payload:      []byte(`{"contents":[{"role":"model","parts":[{"thought":true,"thoughtSignature":"sig-gemini-turn1"}]},{"role":"user","parts":[{"text":"continue"}]}]}`),
		},
	}

	ops := []string{"execute", "stream", "count"}

	for _, tc := range cases {
		for _, op := range ops {
			t.Run(tc.name+"/"+op, func(t *testing.T) {
				mgr := NewManager(nil, &FillFirstSelector{}, nil)
				mgr.SetRetryConfig(0, 0, 0)

				exec := &issue8943Executor{id: tc.provider}
				exec.resetCallsAndArmFailure("", true, rateLimitErr)
				mgr.RegisterExecutor(exec)

				idA := "issue8963-" + tc.name + "-" + op + "-a"
				idB := "issue8963-" + tc.name + "-" + op + "-b"
				registerIssue8943Auth(t, mgr, idA, tc.provider, idA+"@example.com", tc.model)
				registerIssue8943Auth(t, mgr, idB, tc.provider, idB+"@example.com", tc.model)

				if a, ok := mgr.GetByID(idA); ok {
					a.Attributes = map[string]string{"priority": "20"}
					_, _ = mgr.Update(t.Context(), a)
				}
				if b, ok := mgr.GetByID(idB); ok {
					b.Attributes = map[string]string{"priority": "10"}
					_, _ = mgr.Update(t.Context(), b)
				}

				req := cliproxyexecutor.Request{
					Model:   tc.model,
					Payload: tc.payload,
				}
				opts := cliproxyexecutor.Options{
					SourceFormat:    tc.sourceFormat,
					OriginalRequest: tc.payload,
				}

				switch op {
				case "execute":
					if _, errExec := mgr.Execute(t.Context(), []string{tc.provider}, req, opts); errExec != nil {
						t.Fatalf("Execute() error = %v, want failover to healthy sibling %s", errExec, idB)
					}
				case "stream":
					opts.Stream = true
					res, errStream := mgr.ExecuteStream(t.Context(), []string{tc.provider}, req, opts)
					if errStream != nil {
						t.Fatalf("ExecuteStream() error = %v, want failover to healthy sibling %s", errStream, idB)
					}
					for chunk := range res.Chunks {
						if chunk.Err != nil {
							t.Fatalf("ExecuteStream() chunk error = %v", chunk.Err)
						}
					}
				case "count":
					if _, errCount := mgr.ExecuteCount(t.Context(), []string{tc.provider}, req, opts); errCount != nil {
						t.Fatalf("ExecuteCount() error = %v, want failover to healthy sibling %s", errCount, idB)
					}
				}

				calls := exec.snapshotCalls()
				if len(calls) != 2 {
					t.Fatalf("executor calls = %+v, want 2 attempts [%s -> %s]", calls, idA, idB)
				}
				if calls[0].authID != idA || calls[1].authID != idB {
					t.Fatalf("executor call order = [%s, %s], want [%s, %s]", calls[0].authID, calls[1].authID, idA, idB)
				}
			})
		}
	}
}

func TestIssue8963_NonAntigravitySameProviderFailoverInMixedPoolWithAntigravity(t *testing.T) {
	const model = "claude-sonnet-5-5"
	quotaReset := 2 * time.Minute
	rateLimitErr := &issue8943StatusError{
		code:       http.StatusTooManyRequests,
		msg:        "rate limited",
		retryAfter: &quotaReset,
	}
	payload := []byte(`{"model":"claude-sonnet-5-5","messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"plan","signature":"sig-mixed-turn1"}]},{"role":"user","content":"continue"}]}`)

	t.Run("rotates_across_claude_siblings_without_touching_antigravity", func(t *testing.T) {
		mgr := NewManager(nil, &FillFirstSelector{}, nil)
		mgr.SetRetryConfig(0, 0, 0)

		claudeExec := &issue8943Executor{id: "claude"}
		claudeExec.resetCallsAndArmFailure("issue8963-mixed-claude-a", false, rateLimitErr)
		agExec := &issue8943Executor{id: "antigravity", scrubbing: true}
		mgr.RegisterExecutor(claudeExec)
		mgr.RegisterExecutor(agExec)

		registerIssue8943Auth(t, mgr, "issue8963-mixed-claude-a", "claude", "claude-a@example.com", model)
		registerIssue8943Auth(t, mgr, "issue8963-mixed-claude-b", "claude", "claude-b@example.com", model)
		registerIssue8943Auth(t, mgr, "issue8963-mixed-ag-c", "antigravity", "ag-c@example.com", model)

		for id, prio := range map[string]string{
			"issue8963-mixed-claude-a": "30",
			"issue8963-mixed-claude-b": "20",
			"issue8963-mixed-ag-c":     "10",
		} {
			if a, ok := mgr.GetByID(id); ok {
				a.Attributes = map[string]string{"priority": prio}
				_, _ = mgr.Update(t.Context(), a)
			}
		}

		if _, errExec := mgr.Execute(t.Context(), []string{"claude", "antigravity"}, cliproxyexecutor.Request{
			Model:   model,
			Payload: payload,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatClaude,
			OriginalRequest: payload,
		}); errExec != nil {
			t.Fatalf("Execute() error = %v, want failover from claude-a to claude-b", errExec)
		}

		claudeCalls := claudeExec.snapshotCalls()
		if len(claudeCalls) != 2 || claudeCalls[0].authID != "issue8963-mixed-claude-a" || claudeCalls[1].authID != "issue8963-mixed-claude-b" {
			t.Fatalf("claude calls = %+v, want [claude-a -> claude-b]", claudeCalls)
		}
		if agCalls := agExec.snapshotCalls(); len(agCalls) != 0 {
			t.Fatalf("antigravity calls = %+v, want 0", agCalls)
		}
	})

	t.Run("still_blocks_cross_provider_replay_from_claude_onto_antigravity", func(t *testing.T) {
		mgr := NewManager(nil, &FillFirstSelector{}, nil)
		mgr.SetRetryConfig(0, 0, 0)

		claudeExec := &issue8943Executor{id: "claude"}
		claudeExec.resetCallsAndArmFailure("issue8963-mixed-stop-claude-a", false, rateLimitErr)
		agExec := &issue8943Executor{id: "antigravity", scrubbing: true}
		mgr.RegisterExecutor(claudeExec)
		mgr.RegisterExecutor(agExec)

		registerIssue8943Auth(t, mgr, "issue8963-mixed-stop-claude-a", "claude", "claude-a@example.com", model)
		registerIssue8943Auth(t, mgr, "issue8963-mixed-stop-ag-b", "antigravity", "ag-b@example.com", model)

		for id, prio := range map[string]string{
			"issue8963-mixed-stop-claude-a": "30",
			"issue8963-mixed-stop-ag-b":     "10",
		} {
			if a, ok := mgr.GetByID(id); ok {
				a.Attributes = map[string]string{"priority": prio}
				_, _ = mgr.Update(t.Context(), a)
			}
		}

		_, errExec := mgr.Execute(t.Context(), []string{"claude", "antigravity"}, cliproxyexecutor.Request{
			Model:   model,
			Payload: payload,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatClaude,
			OriginalRequest: payload,
		})
		var sc interface{ StatusCode() int }
		if !errors.As(errExec, &sc) || sc.StatusCode() != http.StatusTooManyRequests {
			t.Fatalf("Execute() error = %v, want preserved HTTP 429", errExec)
		}
		if agCalls := agExec.snapshotCalls(); len(agCalls) != 0 {
			t.Fatalf("signed claude request unexpectedly replayed onto antigravity: %+v", agCalls)
		}
	})
}

func TestIssue8963_HomeModeNonAntigravitySignedHistoryFailoverAndAntigravityIsolation(t *testing.T) {
	const xaiModel = "grok-4.6"
	const agModel = "gemini-4-neon"
	quotaReset := 2 * time.Minute
	rateLimitErr := &issue8943StatusError{
		code:       http.StatusTooManyRequests,
		msg:        "rate limited",
		retryAfter: &quotaReset,
	}
	prepErr := &Error{
		Code:       "prepare_failed",
		Message:    "transient prepare failure",
		Retryable:  true,
		HTTPStatus: http.StatusServiceUnavailable,
	}
	xaiPayload := []byte(`{"model":"grok-4.6","input":[{"type":"reasoning","encrypted_content":"enc-xai-home-turn1"},{"type":"message","role":"user","content":"continue"}]}`)
	agPayload := []byte(`{"request":{"contents":[{"role":"model","parts":[{"thoughtSignature":"sig-ag-home-turn1"}]},{"role":"user","parts":[{"text":"continue"}]}]}}`)

	for _, op := range []string{"execute", "stream"} {
		t.Run("home_non_antigravity_429_failover/"+op, func(t *testing.T) {
			xaiExec := &issue8943Executor{id: "xai"}
			xaiExec.resetCallsAndArmFailure("issue8963-home-xai-a", false, rateLimitErr)

			disp := &issue8943HomePluginDispatcher{
				entries: []homeAuthDispatchResponse{
					{
						Model: xaiModel,
						Auth: Auth{
							ID:       "issue8963-home-xai-a",
							Provider: "xai",
							Status:   StatusActive,
						},
					},
					{
						Model: xaiModel,
						Auth: Auth{
							ID:       "issue8963-home-xai-b",
							Provider: "xai",
							Status:   StatusActive,
						},
					},
				},
			}

			mgr := NewManager(nil, &RoundRobinSelector{}, nil)
			mgr.SetRetryConfig(0, 0, 0)
			mgr.SetConfig(&internalconfig.Config{
				Home: internalconfig.HomeConfig{Enabled: true},
			})
			mgr.PublishHomeDispatch(disp, executionregistry.New(), 1)
			mgr.RegisterExecutor(xaiExec)

			req := cliproxyexecutor.Request{Model: xaiModel, Payload: xaiPayload}
			opts := cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatOpenAIResponse,
				OriginalRequest: xaiPayload,
			}
			if op == "execute" {
				if _, errExec := mgr.Execute(t.Context(), []string{"xai"}, req, opts); errExec != nil {
					t.Fatalf("Execute() error = %v, want Home failover to xai-b", errExec)
				}
			} else {
				opts.Stream = true
				res, errStream := mgr.ExecuteStream(t.Context(), []string{"xai"}, req, opts)
				if errStream != nil {
					t.Fatalf("ExecuteStream() error = %v, want Home failover to xai-b", errStream)
				}
				for chunk := range res.Chunks {
					if chunk.Err != nil {
						t.Fatalf("ExecuteStream() chunk error = %v", chunk.Err)
					}
				}
			}

			calls := xaiExec.snapshotCalls()
			if len(calls) != 2 || calls[0].authID != "issue8963-home-xai-a" || calls[1].authID != "issue8963-home-xai-b" {
				t.Fatalf("xai calls = %+v, want [xai-a -> xai-b]", calls)
			}
		})

		t.Run("home_non_antigravity_prepare_failure_failover_without_false_cross_account/"+op, func(t *testing.T) {
			xaiExec := &issue8943Executor{
				id:            "xai",
				prepareFailID: "issue8963-home-prep-xai-a",
				prepareErr:    prepErr,
			}

			disp := &issue8943HomePluginDispatcher{
				entries: []homeAuthDispatchResponse{
					{
						Model: xaiModel,
						Auth: Auth{
							ID:       "issue8963-home-prep-xai-a",
							Provider: "xai",
							Status:   StatusActive,
						},
					},
					{
						Model: xaiModel,
						Auth: Auth{
							ID:       "issue8963-home-prep-xai-b",
							Provider: "xai",
							Status:   StatusActive,
						},
					},
				},
			}

			mgr := NewManager(nil, &RoundRobinSelector{}, nil)
			mgr.SetRetryConfig(0, 0, 0)
			mgr.SetConfig(&internalconfig.Config{
				Home: internalconfig.HomeConfig{Enabled: true},
			})
			mgr.PublishHomeDispatch(disp, executionregistry.New(), 1)
			mgr.RegisterExecutor(xaiExec)

			req := cliproxyexecutor.Request{Model: xaiModel, Payload: xaiPayload}
			opts := cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatOpenAIResponse,
				OriginalRequest: xaiPayload,
			}
			if op == "execute" {
				if _, errExec := mgr.Execute(t.Context(), []string{"xai"}, req, opts); errExec != nil {
					t.Fatalf("Execute() error = %v, want Home failover after prepare failure to xai-b", errExec)
				}
			} else {
				opts.Stream = true
				res, errStream := mgr.ExecuteStream(t.Context(), []string{"xai"}, req, opts)
				if errStream != nil {
					t.Fatalf("ExecuteStream() error = %v, want Home failover after prepare failure to xai-b", errStream)
				}
				for chunk := range res.Chunks {
					if chunk.Err != nil {
						t.Fatalf("ExecuteStream() chunk error = %v", chunk.Err)
					}
				}
			}

			calls := xaiExec.snapshotCalls()
			if len(calls) != 1 || calls[0].authID != "issue8963-home-prep-xai-b" {
				t.Fatalf("xai calls = %+v, want single executed call [xai-b]", calls)
			}
			if calls[0].crossAccount {
				t.Fatalf("first executed non-Antigravity auth after prepare failure unexpectedly set CrossAccountFailoverMetadataKey")
			}
		})
	}

	t.Run("home_antigravity_prepare_failure_still_blocks_non_antigravity_redispatch", func(t *testing.T) {
		agExec := &issue8943Executor{
			id:            "antigravity",
			scrubbing:     true,
			prepareFailID: "issue8963-home-ag-prep-a",
			prepareErr:    prepErr,
		}
		openaiExec := &issue8943Executor{id: "openai"}

		disp := &issue8943HomePluginDispatcher{
			entries: []homeAuthDispatchResponse{
				{
					Model: agModel,
					Auth: Auth{
						ID:       "issue8963-home-ag-prep-a",
						Provider: "antigravity",
						Status:   StatusActive,
						Metadata: map[string]any{"refresh_token": "rt-a", "access_token": "tok-a"},
					},
				},
				{
					Model: agModel,
					Auth: Auth{
						ID:       "issue8963-home-openai-b",
						Provider: "openai",
						Status:   StatusActive,
					},
				},
			},
		}

		mgr := NewManager(nil, &RoundRobinSelector{}, nil)
		mgr.SetRetryConfig(0, 0, 0)
		mgr.SetConfig(&internalconfig.Config{
			Home: internalconfig.HomeConfig{Enabled: true},
		})
		mgr.PublishHomeDispatch(disp, executionregistry.New(), 1)
		mgr.RegisterExecutor(agExec)
		mgr.RegisterExecutor(openaiExec)

		_, errExec := mgr.Execute(t.Context(), []string{"antigravity", "openai"}, cliproxyexecutor.Request{
			Model:   agModel,
			Payload: agPayload,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			OriginalRequest: agPayload,
		})
		if errExec == nil {
			t.Fatal("Execute() error = nil, want blocked cross-provider redispatch after Antigravity prepare failure")
		}
		if openaiCalls := openaiExec.snapshotCalls(); len(openaiCalls) != 0 {
			t.Fatalf("signed request after Antigravity prepare failure unexpectedly replayed onto openai: %+v", openaiCalls)
		}
	})
}
