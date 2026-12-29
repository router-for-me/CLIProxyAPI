package executor

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func topLevelJSONKeys(t *testing.T, body []byte) []string {
	t.Helper()
	if !ojson.ValidBytes(body) {
		t.Fatalf("body is not valid JSON: %s", string(body))
	}
	root := ojson.ParseBytes(body)
	if !root.IsObject() {
		t.Fatalf("body is not a JSON object: %s", string(body))
	}
	keys := make([]string, 0, 12)
	root.ForEach(func(key, _ ojson.Result) bool {
		keys = append(keys, key.String())
		return true
	})
	return keys
}

func indexOfKey(keys []string, target string) int {
	for idx, key := range keys {
		if key == target {
			return idx
		}
	}
	return -1
}

func assertEmptyToolsAfterSystemBeforeMetadata(t *testing.T, body []byte) {
	t.Helper()
	tools := ojson.GetBytes(body, "tools")
	if !tools.Exists() {
		t.Fatalf("tools key missing from body: %s", string(body))
	}
	if !tools.IsArray() || tools.Raw != "[]" {
		t.Fatalf("tools = %q, want empty array [] in body: %s", tools.Raw, string(body))
	}

	keys := topLevelJSONKeys(t, body)
	sysIdx := indexOfKey(keys, "system")
	toolsIdx := indexOfKey(keys, "tools")
	metaIdx := indexOfKey(keys, "metadata")
	if sysIdx < 0 || toolsIdx < 0 || metaIdx < 0 {
		t.Fatalf("expected system, tools, and metadata top-level keys; got keys=%v body=%s", keys, string(body))
	}
	if toolsIdx != sysIdx+1 {
		t.Errorf("tools must appear immediately after system; got keys=%v (system=%d tools=%d)", keys, sysIdx, toolsIdx)
	}
	if toolsIdx >= metaIdx {
		t.Errorf("tools must appear before metadata; got keys=%v (tools=%d metadata=%d)", keys, toolsIdx, metaIdx)
	}
}

func TestClaudeIssue8890_SDKCLICloakEmitsEmptyToolsAfterSystemBeforeMetadata(t *testing.T) {
	cases := []struct {
		name         string
		sourceFormat sdktranslator.Format
		payload      []byte
	}{
		{
			name:         "direct messages without system or metadata",
			sourceFormat: sdktranslator.FormatClaude,
			payload:      []byte(`{"model":"claude-opus-5-5","max_tokens":64,"messages":[{"role":"user","content":"hello 8890"}]}`),
		},
		{
			name:         "direct messages with system before messages",
			sourceFormat: sdktranslator.FormatClaude,
			payload:      []byte(`{"model":"claude-opus-5-5","system":[{"type":"text","text":"be concise"}],"messages":[{"role":"user","content":"hello 8890"}],"max_tokens":64}`),
		},
		{
			name:         "direct messages with system and metadata",
			sourceFormat: sdktranslator.FormatClaude,
			payload:      []byte(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"hello 8890"}],"system":"be concise","metadata":{"user_id":"caller-id"},"max_tokens":64}`),
		},
		{
			name:         "direct messages with metadata before system",
			sourceFormat: sdktranslator.FormatClaude,
			payload:      []byte(`{"model":"claude-opus-5-5","metadata":{"user_id":"caller-id"},"messages":[{"role":"user","content":"hello 8890"}],"system":"be concise","max_tokens":64}`),
		},
		{
			name:         "direct short max_tokens=1 request with custom system and test content",
			sourceFormat: sdktranslator.FormatClaude,
			payload:      []byte(`{"model":"claude-opus-5-5","system":"Reply with OK.","max_tokens":1,"messages":[{"role":"user","content":"test"}]}`),
		},
		{
			name:         "translated openai chat without tools",
			sourceFormat: sdktranslator.FormatOpenAI,
			payload:      []byte(`{"model":"claude-opus-5-5","messages":[{"role":"system","content":"be concise"},{"role":"user","content":"hello 8890"}]}`),
		},
		{
			name:         "translated openai responses without tools",
			sourceFormat: sdktranslator.FormatOpenAIResponse,
			payload:      []byte(`{"model":"claude-opus-5-5","instructions":"be concise","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello 8890"}]}]}`),
		},
	}

	for _, stream := range []bool{false, true} {
		mode := "execute"
		if stream {
			mode = "stream"
		}
		for _, tc := range cases {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				var seenBody []byte
				transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					seenBody, _ = io.ReadAll(req.Body)
					if ojson.GetBytes(seenBody, "stream").Bool() {
						sse := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_8890_s\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-opus-5-5\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\n" +
							"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\n" +
							"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": {"text/event-stream"}},
							Body:       io.NopCloser(strings.NewReader(sse)),
							Request:    req,
						}, nil
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"id":"msg_8890","type":"message","model":"claude-opus-5-5","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)),
						Request:    req,
					}, nil
				})

				cfg := &config.Config{
					Claude: config.ClaudeConfig{
						Cloak: config.ClaudeCloakDefaults{
							Entrypoint: config.ClaudeCloakEntrypointSDKCLI,
						},
					},
				}
				auth := directClaudeOAuthAuth()
				auth.Attributes["base_url"] = "https://api.anthropic.com"

				execCtx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
				req := cliproxyexecutor.Request{
					Model:   "claude-opus-5-5",
					Payload: tc.payload,
				}
				opts := cliproxyexecutor.Options{
					SourceFormat: tc.sourceFormat,
					Stream:       stream,
					Headers:      http.Header{"User-Agent": {"curl/8.7.1"}},
				}

				executor := NewClaudeExecutor(cfg)
				if stream {
					res, errStream := executor.ExecuteStream(execCtx, auth, req, opts)
					if errStream != nil {
						t.Fatalf("ExecuteStream() error = %v", errStream)
					}
					for chunk := range res.Chunks {
						if chunk.Err != nil {
							t.Fatalf("stream chunk error = %v", chunk.Err)
						}
					}
				} else {
					if _, errExec := executor.Execute(execCtx, auth, req, opts); errExec != nil {
						t.Fatalf("Execute() error = %v", errExec)
					}
				}

				assertEmptyToolsAfterSystemBeforeMetadata(t, seenBody)

				resigned, errSign := signAnthropicMessagesBody(seenBody)
				if errSign != nil {
					t.Fatalf("signAnthropicMessagesBody() error = %v", errSign)
				}
				if !bytes.Equal(resigned, seenBody) {
					t.Errorf("CCH signature mismatch after emitting empty tools:\ngot:  %s\nwant: %s", string(seenBody), string(resigned))
				}
			})
		}
	}
	t.Run("non-oauth api key with explicit sdk-cli cloak emits empty tools before metadata", func(t *testing.T) {
		cfg := &config.Config{
			ClaudeKey: []config.ClaudeKey{{
				APIKey:  "sk-ant-api03-issue8890-key",
				BaseURL: "https://api.anthropic.com",
				Cloak: &config.CloakConfig{
					Mode:       "always",
					Entrypoint: config.ClaudeCloakEntrypointSDKCLI,
				},
			}},
		}
		auth := directClaudeOAuthAuth()
		auth.ID = "claude-api-key-8890"
		auth.Attributes = map[string]string{
			"api_key":  "sk-ant-api03-issue8890-key",
			"base_url": "https://api.anthropic.com",
		}
		auth.Metadata = nil
		payload := []byte(`{"model":"claude-opus-5-5","system":"be concise","messages":[{"role":"user","content":"hello 8890"}],"max_tokens":64}`)
		got, cloaked, errCloak := applyCloaking(directClaudeMessagesContext(), cfg, auth, payload, "sk-ant-api03-issue8890-key", false, false)
		if errCloak != nil {
			t.Fatalf("applyCloaking() error = %v", errCloak)
		}
		if !cloaked {
			t.Fatal("applyCloaking() cloaked = false, want true")
		}
		assertEmptyToolsAfterSystemBeforeMetadata(t, got)
	})
}

func TestClaudeIssue8890_SDKCLICloakPreservesCallerTools(t *testing.T) {
	cfg := &config.Config{
		Claude: config.ClaudeConfig{
			Cloak: config.ClaudeCloakDefaults{
				Entrypoint: config.ClaudeCloakEntrypointSDKCLI,
			},
		},
	}
	auth := directClaudeOAuthAuth()
	ctx := directClaudeMessagesContext()

	t.Run("non-empty caller tools stay unchanged", func(t *testing.T) {
		payload := []byte(`{"model":"claude-opus-5-5","max_tokens":64,"tools":[{"name":"echo","description":"echo input","input_schema":{"type":"object","properties":{"text":{"type":"string"}}}}],"messages":[{"role":"user","content":"hi"}]}`)
		got, cloaked, errCloak := applyCloaking(ctx, cfg, auth, payload, "sk-ant-oat-test", false, true)
		if errCloak != nil {
			t.Fatalf("applyCloaking() error = %v", errCloak)
		}
		if !cloaked {
			t.Fatal("applyCloaking() cloaked = false, want true")
		}
		tools := ojson.GetBytes(got, "tools")
		if !tools.IsArray() || len(tools.Array()) != 1 || tools.Get("0.name").String() != "echo" {
			t.Fatalf("caller tools mutated unexpectedly: %s", tools.Raw)
		}
		keys := topLevelJSONKeys(t, got)
		if indexOfKey(keys, "tools") != 2 {
			t.Errorf("existing tools key was repositioned: keys=%v", keys)
		}
	})

	t.Run("explicit empty caller tools keep position", func(t *testing.T) {
		payload := []byte(`{"model":"claude-opus-5-5","tools":[],"max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`)
		got, cloaked, errCloak := applyCloaking(ctx, cfg, auth, payload, "sk-ant-oat-test", false, true)
		if errCloak != nil {
			t.Fatalf("applyCloaking() error = %v", errCloak)
		}
		if !cloaked {
			t.Fatal("applyCloaking() cloaked = false, want true")
		}
		if tools := ojson.GetBytes(got, "tools"); !tools.IsArray() || tools.Raw != "[]" {
			t.Fatalf("tools = %q, want []", tools.Raw)
		}
		keys := topLevelJSONKeys(t, got)
		if indexOfKey(keys, "tools") != 1 {
			t.Errorf("caller-provided empty tools key was repositioned: keys=%v", keys)
		}
	})
}

func TestClaudeIssue8890_NonSDKCLITrafficAndProbesUnchanged(t *testing.T) {
	ctx := directClaudeMessagesContext()
	basePayload := []byte(`{"model":"claude-opus-5-5","max_tokens":64,"messages":[{"role":"user","content":"hello"}]}`)

	t.Run("default cli entrypoint does not inject empty tools", func(t *testing.T) {
		auth := directClaudeOAuthAuth()
		got, cloaked, errCloak := applyCloaking(ctx, &config.Config{}, auth, basePayload, "sk-ant-oat-test", false, true)
		if errCloak != nil {
			t.Fatalf("applyCloaking() error = %v", errCloak)
		}
		if !cloaked {
			t.Fatal("cloaked = false, want true")
		}
		if ojson.GetBytes(got, "tools").Exists() {
			t.Fatalf("default cli entrypoint must not inject tools when absent: %s", string(got))
		}
	})

	t.Run("confirmed native sdk-cli passthrough does not inject empty tools", func(t *testing.T) {
		cfg := &config.Config{
			Claude: config.ClaudeConfig{
				Cloak: config.ClaudeCloakDefaults{Entrypoint: config.ClaudeCloakEntrypointSDKCLI},
			},
		}
		auth := directClaudeOAuthAuth()
		got, cloaked, errCloak := applyCloaking(ctx, cfg, auth, basePayload, "sk-ant-oat-test", true, true)
		if errCloak != nil {
			t.Fatalf("applyCloaking() error = %v", errCloak)
		}
		if cloaked {
			t.Fatal("cloaked = true, want false for confirmed native client")
		}
		if ojson.GetBytes(got, "tools").Exists() {
			t.Fatalf("confirmed native client must not have tools injected: %s", string(got))
		}
	})

	t.Run("cloak mode never does not inject empty tools", func(t *testing.T) {
		cfg := &config.Config{
			Claude: config.ClaudeConfig{
				Cloak: config.ClaudeCloakDefaults{Entrypoint: config.ClaudeCloakEntrypointSDKCLI},
			},
		}
		auth := directClaudeOAuthAuth()
		auth.Attributes["cloak_mode"] = "never"
		got, cloaked, errCloak := applyCloaking(ctx, cfg, auth, basePayload, "sk-ant-oat-test", false, true)
		if errCloak != nil {
			t.Fatalf("applyCloaking() error = %v", errCloak)
		}
		if cloaked {
			t.Fatal("cloaked = true, want false when cloak_mode=never")
		}
		if ojson.GetBytes(got, "tools").Exists() {
			t.Fatalf("cloak_mode=never must not inject tools: %s", string(got))
		}
	})

	t.Run("confirmed native quota probe omits empty tools", func(t *testing.T) {
		cfg := &config.Config{
			Claude: config.ClaudeConfig{
				Cloak: config.ClaudeCloakDefaults{Entrypoint: config.ClaudeCloakEntrypointSDKCLI},
			},
		}
		auth := directClaudeOAuthAuth()
		probePayload := []byte(`{"model":"claude-haiku-4-5-20251001","max_tokens":1,"messages":[{"role":"user","content":"quota"}]}`)
		got, cloaked, errCloak := applyCloaking(ctx, cfg, auth, probePayload, "sk-ant-oat-test", true, true)
		if errCloak != nil {
			t.Fatalf("applyCloaking() error = %v", errCloak)
		}
		if cloaked {
			t.Fatal("cloaked = true, want false for confirmed native quota probe")
		}
		if ojson.GetBytes(got, "tools").Exists() {
			t.Fatalf("confirmed native quota probe must not inject tools: %s", string(got))
		}
	})

	t.Run("sdk-cli title helper emits empty tools", func(t *testing.T) {
		cfg := &config.Config{
			Claude: config.ClaudeConfig{
				Cloak: config.ClaudeCloakDefaults{Entrypoint: config.ClaudeCloakEntrypointSDKCLI},
			},
		}
		auth := directClaudeOAuthAuth()
		titlePayload := []byte(`{"model":"claude-haiku-4-5-20251001","max_tokens":128,"system":"Return a short title for this conversation.","messages":[{"role":"user","content":"Summarize this chat"}]}`)
		got, cloaked, errCloak := applyCloaking(ctx, cfg, auth, titlePayload, "sk-ant-oat-test", false, true)
		if errCloak != nil {
			t.Fatalf("applyCloaking() error = %v", errCloak)
		}
		if !cloaked {
			t.Fatal("cloaked = false, want true")
		}
		if tools := ojson.GetBytes(got, "tools"); !tools.Exists() || !tools.IsArray() || tools.Raw != "[]" {
			t.Fatalf("sdk-cli title helper tools = %q (exists=%v), want []", tools.Raw, tools.Exists())
		}
	})

	t.Run("sdk-cli count_tokens does not inject empty tools", func(t *testing.T) {
		var seenCountBody []byte
		transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			seenCountBody, _ = io.ReadAll(req.Body)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"input_tokens":10}`)),
				Request:    req,
			}, nil
		})
		cfg := &config.Config{
			Claude: config.ClaudeConfig{
				Cloak: config.ClaudeCloakDefaults{Entrypoint: config.ClaudeCloakEntrypointSDKCLI},
			},
		}
		auth := directClaudeOAuthAuth()
		auth.Attributes["base_url"] = "https://api.anthropic.com"
		execCtx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
		_, errCount := NewClaudeExecutor(cfg).CountTokens(execCtx, auth, cliproxyexecutor.Request{
			Model:   "claude-opus-5-5",
			Payload: basePayload,
		}, cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatClaude,
			Headers:      http.Header{"User-Agent": {"curl/8.7.1"}},
		})
		if errCount != nil {
			t.Fatalf("CountTokens() error = %v", errCount)
		}
		if ojson.GetBytes(seenCountBody, "tools").Exists() {
			t.Fatalf("count_tokens must not inject empty tools: %s", string(seenCountBody))
		}
	})
}

func TestClaudeIssue8890_SDKCLIEmptyToolsRespectsPayloadBarrier(t *testing.T) {
	runWithPayloadConfig := func(t *testing.T, payloadCfg config.PayloadConfig) []byte {
		t.Helper()
		var seenBody []byte
		transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			seenBody, _ = io.ReadAll(req.Body)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"id":"msg_barrier_8890","type":"message","model":"claude-opus-5-5","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)),
				Request:    req,
			}, nil
		})
		cfg := &config.Config{
			Claude: config.ClaudeConfig{
				Cloak: config.ClaudeCloakDefaults{Entrypoint: config.ClaudeCloakEntrypointSDKCLI},
			},
			Payload: payloadCfg,
		}
		auth := directClaudeOAuthAuth()
		auth.Attributes["base_url"] = "https://api.anthropic.com"
		execCtx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
		payload := []byte(`{"model":"claude-opus-5-5","max_tokens":64,"messages":[{"role":"user","content":"hello"}]}`)
		if _, errExec := NewClaudeExecutor(cfg).Execute(execCtx, auth, cliproxyexecutor.Request{
			Model:   "claude-opus-5-5",
			Payload: payload,
		}, cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatClaude,
			Headers:      http.Header{"User-Agent": {"curl/8.7.1"}},
		}); errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}
		return seenBody
	}

	t.Run("payload filter removes cloaked empty tools", func(t *testing.T) {
		body := runWithPayloadConfig(t, config.PayloadConfig{
			Filter: []config.PayloadFilterRule{{
				Models: []config.PayloadModelRule{{Name: "claude-opus-5-5", Protocol: "claude"}},
				Params: []string{"tools"},
			}},
		})
		if ojson.GetBytes(body, "tools").Exists() {
			t.Fatalf("payload.filter did not remove cloaked tools: %s", string(body))
		}
	})

	t.Run("payload override replaces cloaked empty tools", func(t *testing.T) {
		body := runWithPayloadConfig(t, config.PayloadConfig{
			OverrideRaw: []config.PayloadRule{{
				Models: []config.PayloadModelRule{{Name: "claude-opus-5-5", Protocol: "claude"}},
				Params: map[string]any{"tools": `[{"name":"override_tool","description":"desc","input_schema":{"type":"object"}}]`},
			}},
		})
		if got := ojson.GetBytes(body, "tools.0.name").String(); got != "override_tool" {
			t.Fatalf("tools.0.name = %q, want override_tool; body=%s", got, string(body))
		}
	})

	t.Run("payload default still applies when caller omitted tools", func(t *testing.T) {
		body := runWithPayloadConfig(t, config.PayloadConfig{
			DefaultRaw: []config.PayloadRule{{
				Models: []config.PayloadModelRule{{Name: "claude-opus-5-5", Protocol: "claude"}},
				Params: map[string]any{"tools": `[{"name":"default_tool","description":"desc","input_schema":{"type":"object"}}]`},
			}},
		})
		if got := ojson.GetBytes(body, "tools.0.name").String(); got != "default_tool" {
			t.Fatalf("tools.0.name = %q, want default_tool; body=%s", got, string(body))
		}
	})
}

func TestClaudeIssue8890_DuplicateMetadataStillRejected(t *testing.T) {
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		t.Fatal("upstream must not be called for duplicate metadata payload")
		return nil, nil
	})
	cfg := &config.Config{
		Claude: config.ClaudeConfig{
			Cloak: config.ClaudeCloakDefaults{Entrypoint: config.ClaudeCloakEntrypointSDKCLI},
		},
	}
	auth := directClaudeOAuthAuth()
	auth.Attributes["base_url"] = "https://api.anthropic.com"
	execCtx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	dupPayload := []byte(`{"model":"claude-opus-5-5","metadata":{"user_id":"a"},"metadata":{"user_id":"b"},"messages":[{"role":"user","content":"hello"}],"max_tokens":64}`)
	_, errExec := NewClaudeExecutor(cfg).Execute(execCtx, auth, cliproxyexecutor.Request{
		Model:   "claude-opus-5-5",
		Payload: dupPayload,
	}, cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatClaude,
		Headers:      http.Header{"User-Agent": {"curl/8.7.1"}},
	})
	if errExec == nil {
		t.Fatal("Execute() error = nil, want duplicate metadata rejection")
	}
}

func TestClaudeIssue8890_EmptyToolsPropagatesDocMutationErrors(t *testing.T) {
	t.Run("fast path mutation error is returned", func(t *testing.T) {
		doc := ojson.NewDocString(`{"model":"claude-opus-5-5","system":[]`)
		changed, errTools := ensureClaudeSDKCLIEmptyToolsDoc(doc)
		if errTools == nil {
			t.Fatalf("ensureClaudeSDKCLIEmptyToolsDoc() error = nil (changed=%v), want error for truncated JSON object", changed)
		}
		if changed {
			t.Fatalf("ensureClaudeSDKCLIEmptyToolsDoc() changed = true, want false on error")
		}
	})

	t.Run("reorder path mutation error is returned", func(t *testing.T) {
		doc := ojson.NewDocString(`{"model":"claude-opus-5-5","system":[],"messages":[`)
		changed, errTools := ensureClaudeSDKCLIEmptyToolsDoc(doc)
		if errTools == nil {
			t.Fatalf("ensureClaudeSDKCLIEmptyToolsDoc() error = nil (changed=%v), want error for truncated trailing member", changed)
		}
		if changed {
			t.Fatalf("ensureClaudeSDKCLIEmptyToolsDoc() changed = true, want false on error")
		}
	})

	t.Run("applyCloakingInternalDoc propagates mutation error", func(t *testing.T) {
		cfg := &config.Config{
			Claude: config.ClaudeConfig{
				Cloak: config.ClaudeCloakDefaults{Entrypoint: config.ClaudeCloakEntrypointSDKCLI},
			},
		}
		auth := directClaudeOAuthAuth()
		doc := ojson.NewDocString(`{"model":"claude-opus-5-5","system":[],"messages":[`)
		cloaked, changed, errCloak := applyCloakingInternalDoc(
			directClaudeMessagesContext(),
			cfg,
			auth,
			doc,
			"sk-ant-oat-test",
			false,
			true,
			false,
		)
		if errCloak == nil {
			t.Fatalf("applyCloakingInternalDoc() error = nil (cloaked=%v changed=%v), want mutation error", cloaked, changed)
		}
	})
}
