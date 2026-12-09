package auth

import (
	"context"
	"net/http"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestNonAntigravitySignedAndBoundFailoverAcrossProvidersAndEntryPoints(t *testing.T) {
	t.Parallel()

	retryAfter := 5 * time.Minute
	statusCases := []struct {
		name string
		err  error
	}{
		{
			name: "503_overloaded",
			err:  &issue8943StatusError{code: http.StatusServiceUnavailable, msg: "server_is_overloaded", retryAfter: &retryAfter},
		},
		{
			name: "429_quota",
			err:  &issue8943StatusError{code: http.StatusTooManyRequests, msg: "usage_limit_reached", retryAfter: &retryAfter},
		},
	}

	providerCases := []struct {
		name         string
		provider     string
		model        string
		sourceFormat sdktranslator.Format
		payloads     map[string][]byte
	}{
		{
			name:         "codex",
			provider:     "codex",
			model:        "gpt-6.2-astra",
			sourceFormat: sdktranslator.FormatOpenAIResponse,
			payloads: map[string][]byte{
				"none":   []byte(`{"model":"gpt-6.2-astra","input":[{"role":"user","content":"hi"}]}`),
				"signed": []byte(`{"model":"gpt-6.2-astra","input":[{"type":"reasoning","encrypted_content":"enc-codex-turn-1"},{"role":"user","content":"continue"}]}`),
				"bound":  []byte(`{"model":"gpt-6.2-astra","input":[{"type":"function_call_output","output":{"encrypted_content":"enc-nested-bound"}},{"role":"user","content":"continue"}]}`),
			},
		},
		{
			name:         "claude",
			provider:     "claude",
			model:        "claude-opus-5-5",
			sourceFormat: sdktranslator.FormatClaude,
			payloads: map[string][]byte{
				"none":   []byte(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"hi"}]}`),
				"signed": []byte(`{"model":"claude-opus-5-5","messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"...","signature":"sig-claude-1"}]},{"role":"user","content":"continue"}]}`),
				"bound":  []byte(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":[{"type":"tool_result","content":[{"type":"thinking","signature":"sig-nested-tool"}]}]}]}`),
			},
		},
		{
			name:         "xai",
			provider:     "xai",
			model:        "grok-4",
			sourceFormat: sdktranslator.FormatOpenAIResponse,
			payloads: map[string][]byte{
				"none":   []byte(`{"model":"grok-4","input":[{"role":"user","content":"hi"}]}`),
				"signed": []byte(`{"model":"grok-4","input":[{"type":"reasoning","encrypted_content":"enc-xai-turn-1"},{"role":"user","content":"continue"}]}`),
				"bound":  []byte(`{"model":"grok-4","input":[{"type":"function_call_output","output":{"encrypted_content":"enc-xai-nested"}},{"role":"user","content":"continue"}]}`),
			},
		},
		{
			name:         "gemini_cli",
			provider:     "gemini-cli",
			model:        "gemini-2.5-pro",
			sourceFormat: sdktranslator.FormatGemini,
			payloads: map[string][]byte{
				"none":   []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
				"signed": []byte(`{"contents":[{"role":"model","parts":[{"thoughtSignature":"sig-gemini-1"}]},{"role":"user","parts":[{"text":"continue"}]}]}`),
				"bound":  []byte(`{"request":{"aicode":{"continuationToken":"cont-1"}},"contents":[{"role":"user","parts":[{"text":"continue"}]}]}`),
			},
		},
	}

	entryPoints := []string{"execute", "stream", "count"}

	for _, pc := range providerCases {
		for materialKind, payload := range pc.payloads {
			for _, sc := range statusCases {
				for _, ep := range entryPoints {
					caseName := pc.name + "/" + materialKind + "/" + sc.name + "/" + ep
					t.Run(caseName, func(t *testing.T) {
						mgr := NewManager(nil, &RoundRobinSelector{}, nil)
						mgr.SetConfig(&internalconfig.Config{})
						mgr.SetRetryConfig(1, 0, 0)

						exec := &issue8943Executor{id: pc.provider, scrubbing: false}
						mgr.RegisterExecutor(exec)

						authA := pc.provider + "-a-" + materialKind + "-" + sc.name + "-" + ep
						authB := pc.provider + "-b-" + materialKind + "-" + sc.name + "-" + ep
						registerIssue8943Auth(t, mgr, authA, pc.provider, authA+"@example.com", pc.model)
						registerIssue8943Auth(t, mgr, authB, pc.provider, authB+"@example.com", pc.model)

						exec.resetCallsAndArmFailure("", true, sc.err)

						req := cliproxyexecutor.Request{
							Model:   pc.model,
							Payload: payload,
						}
						opts := cliproxyexecutor.Options{
							SourceFormat:    pc.sourceFormat,
							OriginalRequest: payload,
							Stream:          ep == "stream",
						}

						switch ep {
						case "execute":
							resp, err := mgr.Execute(t.Context(), []string{pc.provider}, req, opts)
							if err != nil {
								t.Fatalf("Execute() error = %v, want failover success", err)
							}
							if string(resp.Payload) != `{"ok":true}` {
								t.Fatalf("Execute() payload = %q, want ok", string(resp.Payload))
							}
						case "stream":
							streamRes, err := mgr.ExecuteStream(t.Context(), []string{pc.provider}, req, opts)
							if err != nil {
								t.Fatalf("ExecuteStream() error = %v, want failover success", err)
							}
							var chunks int
							for range streamRes.Chunks {
								chunks++
							}
							if chunks == 0 {
								t.Fatalf("ExecuteStream() delivered 0 chunks")
							}
						case "count":
							resp, err := mgr.ExecuteCount(t.Context(), []string{pc.provider}, req, opts)
							if err != nil {
								t.Fatalf("ExecuteCount() error = %v, want failover success", err)
							}
							if string(resp.Payload) != `{"totalTokens":42}` {
								t.Fatalf("ExecuteCount() payload = %q, want totalTokens=42", string(resp.Payload))
							}
						}

						calls := exec.snapshotCalls()
						if len(calls) != 2 {
							t.Fatalf("executor calls = %+v, want 2 calls (A then B)", calls)
						}
						if calls[0].authID == calls[1].authID {
							t.Fatalf("expected failover to a distinct credential, got %+v", calls)
						}
					})
				}
			}
		}
	}
}

func TestNonAntigravitySignedFailover_InterceptorIntroducedSignature(t *testing.T) {
	t.Parallel()

	mgr := NewManager(nil, &RoundRobinSelector{}, nil)
	mgr.SetConfig(&internalconfig.Config{})
	mgr.SetRetryConfig(1, 0, 0)

	exec := &issue8943Executor{id: "codex", scrubbing: false}
	mgr.RegisterExecutor(exec)

	const model = "gpt-6.2-astra-interceptor"
	registerIssue8943Auth(t, mgr, "codex-int-a", "codex", "a@example.com", model)
	registerIssue8943Auth(t, mgr, "codex-int-b", "codex", "b@example.com", model)

	exec.resetCallsAndArmFailure("", true, &issue8943StatusError{
		code: http.StatusServiceUnavailable,
		msg:  "server_is_overloaded",
	})

	initialPayload := []byte(`{"model":"gpt-6.2-astra-interceptor","input":[{"role":"user","content":"hi"}]}`)
	rewrittenPayload := []byte(`{"model":"gpt-6.2-astra-interceptor","input":[{"type":"reasoning","encrypted_content":"enc-from-interceptor"},{"role":"user","content":"hi"}]}`)

	opts := cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		OriginalRequest: initialPayload,
		Stream:          true,
		RequestAfterAuthInterceptor: func(_ context.Context, _ cliproxyexecutor.RequestAfterAuthInterceptRequest) cliproxyexecutor.RequestAfterAuthInterceptResponse {
			return cliproxyexecutor.RequestAfterAuthInterceptResponse{Body: rewrittenPayload}
		},
	}

	streamRes, err := mgr.ExecuteStream(t.Context(), []string{"codex"}, cliproxyexecutor.Request{
		Model:   model,
		Payload: initialPayload,
	}, opts)
	if err != nil {
		t.Fatalf("ExecuteStream() error = %v, want failover success", err)
	}
	for range streamRes.Chunks {
	}
	calls := exec.snapshotCalls()
	if len(calls) != 2 || calls[0].authID == calls[1].authID {
		t.Fatalf("executor calls = %+v, want failover across 2 distinct codex credentials", calls)
	}
}

func TestNonAntigravitySignedFailover_HomePreCommitDispatchedIsolation(t *testing.T) {
	t.Parallel()

	t.Run("codex_to_codex_precommit_allowed", func(t *testing.T) {
		ctx := withAntigravityRequestCredentialTracking(t.Context(), cliproxyexecutor.Request{
			Model:   "gpt-6.2-astra",
			Payload: []byte(`{"input":[{"type":"reasoning","encrypted_content":"enc-1"}]}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse})

		codexExec := &issue8943Executor{id: "codex", scrubbing: false}
		recordRequestDispatchedAuth(ctx, "codex", codexExec, "codex-a")

		err := verifyAntigravityRequestCredentialForExecutor(ctx, "codex", codexExec, &Auth{ID: "codex-b", Provider: "codex"}, false)
		if err != nil {
			t.Fatalf("codex->codex pre-commit failover rejected: %v", err)
		}
	})

	t.Run("antigravity_to_codex_precommit_rejected", func(t *testing.T) {
		ctx := withAntigravityRequestCredentialTracking(t.Context(), cliproxyexecutor.Request{
			Model:   "gemini-2.5-pro",
			Payload: []byte(`{"contents":[{"role":"model","parts":[{"thoughtSignature":"sig-ag-1"}]}]}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini})

		agExec := &issue8943Executor{id: "antigravity", scrubbing: true}
		codexExec := &issue8943Executor{id: "codex", scrubbing: false}
		recordRequestDispatchedAuth(ctx, "antigravity", agExec, "ag-a")

		err := verifyAntigravityRequestCredentialForExecutor(ctx, "codex", codexExec, &Auth{ID: "codex-b", Provider: "codex"}, false)
		if !isAntigravityCredentialReplayError(err) {
			t.Fatalf("antigravity->codex pre-commit failover err = %v, want antigravityCredentialReplayError", err)
		}
	})

	t.Run("codex_to_antigravity_precommit_rejected", func(t *testing.T) {
		ctx := withAntigravityRequestCredentialTracking(t.Context(), cliproxyexecutor.Request{
			Model:   "gpt-6.2-astra",
			Payload: []byte(`{"input":[{"type":"reasoning","encrypted_content":"enc-1"}]}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse})

		codexExec := &issue8943Executor{id: "codex", scrubbing: false}
		agExec := &issue8943Executor{id: "antigravity", scrubbing: true}
		recordRequestDispatchedAuth(ctx, "codex", codexExec, "codex-a")

		err := verifyAntigravityRequestCredentialForExecutor(ctx, "antigravity", agExec, &Auth{ID: "ag-b", Provider: "antigravity"}, false)
		if !isAntigravityCredentialReplayError(err) {
			t.Fatalf("codex->antigravity pre-commit failover err = %v, want antigravityCredentialReplayError", err)
		}
	})

	t.Run("committed_codex_to_antigravity_rejected", func(t *testing.T) {
		ctx := withAntigravityRequestCredentialTracking(t.Context(), cliproxyexecutor.Request{
			Model:   "gpt-6.2-astra",
			Payload: []byte(`{"input":[{"type":"reasoning","encrypted_content":"enc-1"}]}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse})

		codexExec := &issue8943Executor{id: "codex", scrubbing: false}
		agExec := &issue8943Executor{id: "antigravity", scrubbing: true}
		if err := verifyAntigravityRequestCredentialForExecutor(ctx, "codex", codexExec, &Auth{ID: "codex-a", Provider: "codex"}, true); err != nil {
			t.Fatalf("commit codex-a: %v", err)
		}
		err := verifyAntigravityRequestCredentialForExecutor(ctx, "antigravity", agExec, &Auth{ID: "ag-b", Provider: "antigravity"}, false)
		if !isAntigravityCredentialReplayError(err) {
			t.Fatalf("committed codex->antigravity err = %v, want antigravityCredentialReplayError", err)
		}
	})

	t.Run("committed_antigravity_to_codex_rejected", func(t *testing.T) {
		ctx := withAntigravityRequestCredentialTracking(t.Context(), cliproxyexecutor.Request{
			Model:   "gemini-2.5-pro",
			Payload: []byte(`{"contents":[{"role":"model","parts":[{"thoughtSignature":"sig-ag-1"}]}]}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini})

		agExec := &issue8943Executor{id: "antigravity", scrubbing: true}
		codexExec := &issue8943Executor{id: "codex", scrubbing: false}
		if err := verifyAntigravityRequestCredentialForExecutor(ctx, "antigravity", agExec, &Auth{ID: "ag-a", Provider: "antigravity"}, true); err != nil {
			t.Fatalf("commit ag-a: %v", err)
		}
		err := verifyAntigravityRequestCredentialForExecutor(ctx, "codex", codexExec, &Auth{ID: "codex-b", Provider: "codex"}, false)
		if !isAntigravityCredentialReplayError(err) {
			t.Fatalf("committed antigravity->codex err = %v, want antigravityCredentialReplayError", err)
		}
	})
}
