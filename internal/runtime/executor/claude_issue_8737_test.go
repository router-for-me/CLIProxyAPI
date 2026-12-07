package executor

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func runClaudeIssue8737Request(
	t *testing.T,
	cfg *config.Config,
	auth *cliproxyauth.Auth,
	model string,
	payload []byte,
	stream bool,
) ([]byte, http.Header) {
	t.Helper()
	return runClaudeIssue8737RequestWithExecutor(t, NewClaudeExecutor(cfg), auth, model, payload, nil, stream)
}

func runClaudeIssue8737RequestWithExecutor(
	t *testing.T,
	exec *ClaudeExecutor,
	auth *cliproxyauth.Auth,
	model string,
	payload []byte,
	extraHeaders http.Header,
	stream bool,
) ([]byte, http.Header) {
	t.Helper()

	var seenBody []byte
	var seenHeaders http.Header
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		seenBody, _ = io.ReadAll(req.Body)
		seenHeaders = req.Header.Clone()
		if stream {
			sse := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_8737\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"" + model + "\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n" +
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
			Body:       io.NopCloser(strings.NewReader(`{"id":"msg_8737","type":"message","model":"` + model + `","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`)),
			Request:    req,
		}, nil
	})

	execCtx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	incoming := http.Header{
		"User-Agent": {"curl/8.7.1"},
	}
	for k, vals := range extraHeaders {
		for _, v := range vals {
			incoming.Add(k, v)
		}
	}
	req := cliproxyexecutor.Request{
		Model:   model,
		Payload: payload,
	}
	opts := cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatClaude,
		OriginalRequest: payload,
		Headers:         incoming,
		Stream:          stream,
	}

	if stream {
		streamRes, errStream := exec.ExecuteStream(execCtx, auth, req, opts)
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		for chunk := range streamRes.Chunks {
			if chunk.Err != nil {
				t.Fatalf("ExecuteStream() chunk error = %v", chunk.Err)
			}
		}
		return seenBody, seenHeaders
	}

	if _, errExec := exec.Execute(execCtx, auth, req, opts); errExec != nil {
		t.Fatalf("Execute() error = %v", errExec)
	}
	return seenBody, seenHeaders
}

func TestClaudeExecutor_CloakedExplicit5mTTLPreservedOnUserAndSystem_Issue8737(t *testing.T) {
	tests := []struct {
		name             string
		model            string
		payload          string
		wantLiteral5mTTL bool
	}{
		{
			name:             "modern model explicit 5m on first user message",
			model:            "claude-sonnet-5",
			payload:          `{"model":"claude-sonnet-5","system":[{"type":"text","text":"caller system"}],"messages":[{"role":"user","content":[{"type":"text","text":"hello","cache_control":{"type":"ephemeral","ttl":"5m"}}]}]}`,
			wantLiteral5mTTL: true,
		},
		{
			name:             "modern model explicit 5m on system block",
			model:            "claude-sonnet-5",
			payload:          `{"model":"claude-sonnet-5","system":[{"type":"text","text":"caller system","cache_control":{"type":"ephemeral","ttl":"5m"}}],"messages":[{"role":"user","content":"hello"}]}`,
			wantLiteral5mTTL: true,
		},
		{
			name:             "legacy model explicit 5m on first user message",
			model:            "claude-sonnet-4-5",
			payload:          `{"model":"claude-sonnet-4-5","system":[{"type":"text","text":"caller system"}],"messages":[{"role":"user","content":[{"type":"text","text":"hello","cache_control":{"type":"ephemeral","ttl":"5m"}}]}]}`,
			wantLiteral5mTTL: true,
		},
		{
			name:             "legacy model explicit 5m on system block",
			model:            "claude-sonnet-4-5",
			payload:          `{"model":"claude-sonnet-4-5","system":[{"type":"text","text":"caller system","cache_control":{"type":"ephemeral","ttl":"5m"}}],"messages":[{"role":"user","content":"hello"}]}`,
			wantLiteral5mTTL: true,
		},
	}

	for _, tc := range tests {
		for _, stream := range []bool{false, true} {
			mode := "execute"
			if stream {
				mode = "stream"
			}
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				auth := directClaudeOAuthAuth()
				auth.Attributes["base_url"] = "https://api.anthropic.com"

				seenBody, seenHeaders := runClaudeIssue8737Request(t, &config.Config{}, auth, tc.model, []byte(tc.payload), stream)

				if helps.ClaudePayloadHas1hTTL(seenBody) {
					t.Fatalf("expected no 1h cache_control TTL when caller explicitly requested 5m, got body: %s", string(seenBody))
				}
				if countCacheControls(seenBody) == 0 {
					t.Fatalf("expected 5m cache_control breakpoints to remain present, got body: %s", string(seenBody))
				}
				if tc.wantLiteral5mTTL && !strings.Contains(string(seenBody), `"ttl":"5m"`) {
					t.Fatalf("expected caller explicit ttl:\"5m\" to survive cloaking, got body: %s", string(seenBody))
				}
				if betas := helps.HeaderValueCaseInsensitive(seenHeaders, "Anthropic-Beta"); strings.Contains(betas, claudeExtendedCacheTTLBeta) {
					t.Fatalf("Anthropic-Beta = %q, must omit %q when outgoing body has no 1h marker", betas, claudeExtendedCacheTTLBeta)
				}
			})
		}
	}
}

func TestClaudeExecutor_ExplicitPromptCacheMode5mOmitsExtendedCacheTTLBeta_Issue8737(t *testing.T) {
	tests := []struct {
		name      string
		payload   string
		wantCount int
		want1h    bool
		wantBeta  bool
	}{
		{
			name:      "explicit mode with bare ephemeral marker",
			payload:   `{"model":"claude-sonnet-5","prompt_cache_options":{"mode":"explicit"},"messages":[{"role":"user","content":[{"type":"text","text":"hello","cache_control":{"type":"ephemeral"}}]}]}`,
			wantCount: 1,
			want1h:    false,
			wantBeta:  false,
		},
		{
			name:      "explicit mode without markers",
			payload:   `{"model":"claude-sonnet-5","prompt_cache_options":{"mode":"explicit"},"messages":[{"role":"user","content":"hello"}]}`,
			wantCount: 0,
			want1h:    false,
			wantBeta:  false,
		},
		{
			name:      "explicit mode with 1h marker keeps extended-cache-ttl beta",
			payload:   `{"model":"claude-sonnet-5","prompt_cache_options":{"mode":"explicit"},"messages":[{"role":"user","content":[{"type":"text","text":"hello","cache_control":{"type":"ephemeral","ttl":"1h"}}]}]}`,
			wantCount: 1,
			want1h:    true,
			wantBeta:  true,
		},
	}

	for _, tc := range tests {
		for _, stream := range []bool{false, true} {
			mode := "execute"
			if stream {
				mode = "stream"
			}
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				auth := directClaudeOAuthAuth()
				auth.Attributes["base_url"] = "https://api.anthropic.com"

				seenBody, seenHeaders := runClaudeIssue8737Request(t, &config.Config{}, auth, "claude-sonnet-5", []byte(tc.payload), stream)

				if got := countCacheControls(seenBody); got != tc.wantCount {
					t.Fatalf("countCacheControls() = %d, want %d: %s", got, tc.wantCount, string(seenBody))
				}
				if got := helps.ClaudePayloadHas1hTTL(seenBody); got != tc.want1h {
					t.Fatalf("ClaudePayloadHas1hTTL() = %v, want %v: %s", got, tc.want1h, string(seenBody))
				}
				betas := helps.HeaderValueCaseInsensitive(seenHeaders, "Anthropic-Beta")
				if got := strings.Contains(betas, claudeExtendedCacheTTLBeta); got != tc.wantBeta {
					t.Fatalf("Anthropic-Beta contains %q = %v, want %v (betas=%q)", claudeExtendedCacheTTLBeta, got, tc.wantBeta, betas)
				}
			})
		}
	}
}

func TestClaudeExecutor_CloakCacheTTL5mAttrMatchesNativeShape_Issue8737(t *testing.T) {
	for _, stream := range []bool{false, true} {
		mode := "execute"
		if stream {
			mode = "stream"
		}
		t.Run("default_5m_no_caller_markers/"+mode, func(t *testing.T) {
			auth := directClaudeOAuthAuth()
			auth.Attributes["base_url"] = "https://api.anthropic.com"
			auth.Attributes["cloak_cache_ttl"] = "5m"

			payload := []byte(`{"model":"claude-sonnet-5","system":[{"type":"text","text":"caller system"}],"messages":[{"role":"user","content":"hello"}]}`)
			seenBody, seenHeaders := runClaudeIssue8737Request(t, &config.Config{}, auth, "claude-sonnet-5", payload, stream)

			if got := countCacheControls(seenBody); got != 3 {
				t.Fatalf("countCacheControls() = %d, want 3 native 5m breakpoints: %s", got, string(seenBody))
			}
			if helps.ClaudePayloadHas1hTTL(seenBody) {
				t.Fatalf("cloak_cache_ttl=5m must not emit 1h ttl: %s", string(seenBody))
			}
			if ttl := ojson.GetBytes(seenBody, "system.1.cache_control.ttl"); ttl.Exists() {
				t.Fatalf("system.1.cache_control.ttl = %q, want omitted (bare ephemeral) under 5m default", ttl.String())
			}
			if betas := helps.HeaderValueCaseInsensitive(seenHeaders, "Anthropic-Beta"); strings.Contains(betas, claudeExtendedCacheTTLBeta) {
				t.Fatalf("Anthropic-Beta = %q, must omit %q under cloak_cache_ttl=5m", betas, claudeExtendedCacheTTLBeta)
			}
		})

		t.Run("default_5m_with_caller_explicit_1h/"+mode, func(t *testing.T) {
			auth := directClaudeOAuthAuth()
			auth.Attributes["base_url"] = "https://api.anthropic.com"
			auth.Attributes["cloak_cache_ttl"] = "5m"

			payload := []byte(`{"model":"claude-sonnet-5","system":[{"type":"text","text":"caller system","cache_control":{"type":"ephemeral","ttl":"1h"}}],"messages":[{"role":"user","content":"hello"}]}`)
			seenBody, seenHeaders := runClaudeIssue8737Request(t, &config.Config{}, auth, "claude-sonnet-5", payload, stream)

			if !helps.ClaudePayloadHas1hTTL(seenBody) {
				t.Fatalf("caller explicit 1h must survive under cloak_cache_ttl=5m: %s", string(seenBody))
			}
			// system[1] precedes the relocated system block in evaluation order, so it must not stay 5m ahead of 1h.
			if ttl := ojson.GetBytes(seenBody, "system.1.cache_control.ttl").String(); ttl != "1h" {
				t.Fatalf("system.1.cache_control.ttl = %q, want 1h to preserve ordering before caller 1h block: %s", ttl, string(seenBody))
			}
			if betas := helps.HeaderValueCaseInsensitive(seenHeaders, "Anthropic-Beta"); !strings.Contains(betas, claudeExtendedCacheTTLBeta) {
				t.Fatalf("Anthropic-Beta = %q, must include %q when outgoing body has 1h marker", betas, claudeExtendedCacheTTLBeta)
			}
		})
	}
}

func TestClaudeExecutor_CloakCacheTTLConfigPrecedenceAndMixedTTL_Issue8737(t *testing.T) {
	basePayload := []byte(`{"model":"claude-sonnet-5","system":[{"type":"text","text":"caller system"}],"messages":[{"role":"user","content":"hello"}]}`)

	t.Run("global upstream.claude.cloak.cache-ttl=5m applies to OAuth", func(t *testing.T) {
		cfg := &config.Config{
			Claude: config.ClaudeConfig{
				Cloak: config.ClaudeCloakDefaults{CacheTTL: config.ClaudeCloakCacheTTL5m},
			},
		}
		auth := directClaudeOAuthAuth()
		auth.Attributes["base_url"] = "https://api.anthropic.com"

		seenBody, seenHeaders := runClaudeIssue8737Request(t, cfg, auth, "claude-sonnet-5", basePayload, false)
		if helps.ClaudePayloadHas1hTTL(seenBody) {
			t.Fatalf("global cloak.cache-ttl=5m must not emit 1h ttl: %s", string(seenBody))
		}
		if betas := helps.HeaderValueCaseInsensitive(seenHeaders, "Anthropic-Beta"); strings.Contains(betas, claudeExtendedCacheTTLBeta) {
			t.Fatalf("Anthropic-Beta = %q, must omit %q under global 5m default", betas, claudeExtendedCacheTTLBeta)
		}
	})

	t.Run("auth attribute cloak_cache_ttl=1h overrides global 5m", func(t *testing.T) {
		cfg := &config.Config{
			Claude: config.ClaudeConfig{
				Cloak: config.ClaudeCloakDefaults{CacheTTL: config.ClaudeCloakCacheTTL5m},
			},
		}
		auth := directClaudeOAuthAuth()
		auth.Attributes["base_url"] = "https://api.anthropic.com"
		auth.Attributes["cloak_cache_ttl"] = "1h"

		seenBody, seenHeaders := runClaudeIssue8737Request(t, cfg, auth, "claude-sonnet-5", basePayload, false)
		if !helps.ClaudePayloadHas1hTTL(seenBody) {
			t.Fatalf("auth cloak_cache_ttl=1h must override global 5m: %s", string(seenBody))
		}
		if betas := helps.HeaderValueCaseInsensitive(seenHeaders, "Anthropic-Beta"); !strings.Contains(betas, claudeExtendedCacheTTLBeta) {
			t.Fatalf("Anthropic-Beta = %q, must include %q when overridden to 1h", betas, claudeExtendedCacheTTLBeta)
		}
	})

	t.Run("Home metadata credential_options.cloak.cache-ttl=5m overrides global 1h", func(t *testing.T) {
		cfg := &config.Config{
			Home: config.HomeConfig{Enabled: true},
			Claude: config.ClaudeConfig{
				Cloak: config.ClaudeCloakDefaults{CacheTTL: config.ClaudeCloakCacheTTL1h},
			},
		}
		auth := directClaudeOAuthAuth()
		auth.Attributes["base_url"] = "https://api.anthropic.com"
		auth.Metadata["credential_options"] = map[string]any{
			"cloak": map[string]any{
				"mode":      "always",
				"cache-ttl": "5m",
			},
		}

		seenBody, seenHeaders := runClaudeIssue8737Request(t, cfg, auth, "claude-sonnet-5", basePayload, false)
		if helps.ClaudePayloadHas1hTTL(seenBody) {
			t.Fatalf("Home credential_options.cloak.cache-ttl=5m must keep 5m: %s", string(seenBody))
		}
		if betas := helps.HeaderValueCaseInsensitive(seenHeaders, "Anthropic-Beta"); strings.Contains(betas, claudeExtendedCacheTTLBeta) {
			t.Fatalf("Anthropic-Beta = %q, must omit %q under Home 5m override", betas, claudeExtendedCacheTTLBeta)
		}
	})

	t.Run("per-key cloak.cache-ttl=5m overrides global 1h on claude-code-cli API key", func(t *testing.T) {
		cfg := &config.Config{
			Claude: config.ClaudeConfig{
				Cloak: config.ClaudeCloakDefaults{CacheTTL: config.ClaudeCloakCacheTTL1h},
			},
			ClaudeKey: []config.ClaudeKey{{
				APIKey:             "sk-ant-api03-8737",
				BaseURL:            "https://api.anthropic.com",
				FingerprintProfile: "claude-code-cli",
				Cloak: &config.CloakConfig{
					Mode:     "always",
					CacheTTL: config.ClaudeCloakCacheTTL5m,
				},
			}},
		}
		auth := &cliproxyauth.Auth{
			ID: "api-key-8737",
			Attributes: map[string]string{
				"api_key":             "sk-ant-api03-8737",
				"base_url":            "https://api.anthropic.com",
				"fingerprint_profile": "claude-code-cli",
			},
		}

		seenBody, seenHeaders := runClaudeIssue8737Request(t, cfg, auth, "claude-sonnet-5", basePayload, false)
		if helps.ClaudePayloadHas1hTTL(seenBody) {
			t.Fatalf("per-key cloak.cache-ttl=5m must keep 5m: %s", string(seenBody))
		}
		if betas := helps.HeaderValueCaseInsensitive(seenHeaders, "Anthropic-Beta"); strings.Contains(betas, claudeExtendedCacheTTLBeta) {
			t.Fatalf("Anthropic-Beta = %q, must omit %q under per-key 5m override", betas, claudeExtendedCacheTTLBeta)
		}
	})

	t.Run("unrecognized cache-ttl falls back safely to OAuth default 1h", func(t *testing.T) {
		cfg := &config.Config{
			Claude: config.ClaudeConfig{
				Cloak: config.ClaudeCloakDefaults{CacheTTL: "30m"},
			},
		}
		auth := directClaudeOAuthAuth()
		auth.Attributes["base_url"] = "https://api.anthropic.com"

		seenBody, seenHeaders := runClaudeIssue8737Request(t, cfg, auth, "claude-sonnet-5", basePayload, false)
		if !helps.ClaudePayloadHas1hTTL(seenBody) {
			t.Fatalf("unrecognized cache-ttl should fall back to OAuth 1h default: %s", string(seenBody))
		}
		if betas := helps.HeaderValueCaseInsensitive(seenHeaders, "Anthropic-Beta"); !strings.Contains(betas, claudeExtendedCacheTTLBeta) {
			t.Fatalf("Anthropic-Beta = %q, want %q on fallback to 1h", betas, claudeExtendedCacheTTLBeta)
		}
	})

	t.Run("top-level cache_control ttl=5m keeps 5m and drops beta", func(t *testing.T) {
		auth := directClaudeOAuthAuth()
		auth.Attributes["base_url"] = "https://api.anthropic.com"
		topLevelPayload := []byte(`{"model":"claude-sonnet-5","cache_control":{"type":"ephemeral","ttl":"5m"},"system":[{"type":"text","text":"caller system"}],"messages":[{"role":"user","content":"hello"}]}`)

		seenBody, seenHeaders := runClaudeIssue8737Request(t, &config.Config{}, auth, "claude-sonnet-5", topLevelPayload, false)
		if helps.ClaudePayloadHas1hTTL(seenBody) {
			t.Fatalf("top-level cache_control ttl=5m must not upgrade any block to 1h: %s", string(seenBody))
		}
		if !strings.Contains(string(seenBody), `"ttl":"5m"`) {
			t.Fatalf("top-level cache_control ttl=5m should survive materialization: %s", string(seenBody))
		}
		if betas := helps.HeaderValueCaseInsensitive(seenHeaders, "Anthropic-Beta"); strings.Contains(betas, claudeExtendedCacheTTLBeta) {
			t.Fatalf("Anthropic-Beta = %q, must omit %q when top-level cache_control is 5m", betas, claudeExtendedCacheTTLBeta)
		}
	})

	t.Run("mixed explicit 1h tools and explicit 5m user keeps both and retains beta", func(t *testing.T) {
		auth := directClaudeOAuthAuth()
		auth.Attributes["base_url"] = "https://api.anthropic.com"
		mixedPayload := []byte(`{"model":"claude-sonnet-5","tools":[{"name":"lookup","description":"lookup","input_schema":{"type":"object"},"cache_control":{"type":"ephemeral","ttl":"1h"}}],"messages":[{"role":"user","content":[{"type":"text","text":"hello","cache_control":{"type":"ephemeral","ttl":"5m"}}]}]}`)

		seenBody, seenHeaders := runClaudeIssue8737Request(t, &config.Config{}, auth, "claude-sonnet-5", mixedPayload, false)
		if got := ojson.GetBytes(seenBody, "tools.0.cache_control.ttl").String(); got != "1h" {
			t.Fatalf("tools.0.cache_control.ttl = %q, want 1h: %s", got, string(seenBody))
		}
		if !strings.Contains(string(seenBody), `"ttl":"5m"`) {
			t.Fatalf("mixed request must preserve caller's explicit 5m marker: %s", string(seenBody))
		}
		if betas := helps.HeaderValueCaseInsensitive(seenHeaders, "Anthropic-Beta"); !strings.Contains(betas, claudeExtendedCacheTTLBeta) {
			t.Fatalf("Anthropic-Beta = %q, must retain %q when tools carry 1h ttl", betas, claudeExtendedCacheTTLBeta)
		}
	})

	t.Run("payload barrier rules remain final and beta matches final body", func(t *testing.T) {
		// 1. User payload override adds 1h ttl onto a 5m-configured request -> beta must be added.
		cfgAdd1h := &config.Config{
			Claude: config.ClaudeConfig{
				Cloak: config.ClaudeCloakDefaults{CacheTTL: config.ClaudeCloakCacheTTL5m},
			},
			Payload: config.PayloadConfig{
				Override: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{Name: "*", Protocol: "claude"}},
					Params: map[string]any{"system.1.cache_control.ttl": "1h"},
				}},
			},
		}
		auth1 := directClaudeOAuthAuth()
		auth1.Attributes["base_url"] = "https://api.anthropic.com"
		seenBody1, seenHeaders1 := runClaudeIssue8737Request(t, cfgAdd1h, auth1, "claude-sonnet-5", basePayload, false)
		if got := ojson.GetBytes(seenBody1, "system.1.cache_control.ttl").String(); got != "1h" {
			t.Fatalf("payload override system.1.cache_control.ttl = %q, want 1h: %s", got, string(seenBody1))
		}
		if betas := helps.HeaderValueCaseInsensitive(seenHeaders1, "Anthropic-Beta"); !strings.Contains(betas, claudeExtendedCacheTTLBeta) {
			t.Fatalf("Anthropic-Beta = %q, must include %q after payload rule adds 1h", betas, claudeExtendedCacheTTLBeta)
		}

		// 2. User payload filter strips ttl fields on a default 1h request -> beta must be dropped.
		cfgDrop1h := &config.Config{
			Payload: config.PayloadConfig{
				Filter: []config.PayloadFilterRule{{
					Models: []config.PayloadModelRule{{Name: "*", Protocol: "claude"}},
					Params: []string{
						"system.1.cache_control.ttl",
						"messages.0.content.1.cache_control.ttl",
						"messages.1.content.0.cache_control.ttl",
					},
				}},
			},
		}
		auth2 := directClaudeOAuthAuth()
		auth2.Attributes["base_url"] = "https://api.anthropic.com"
		seenBody2, seenHeaders2 := runClaudeIssue8737Request(t, cfgDrop1h, auth2, "claude-sonnet-5", basePayload, true)
		if helps.ClaudePayloadHas1hTTL(seenBody2) {
			t.Fatalf("payload filter should have removed all 1h ttl fields: %s", string(seenBody2))
		}
		if betas := helps.HeaderValueCaseInsensitive(seenHeaders2, "Anthropic-Beta"); strings.Contains(betas, claudeExtendedCacheTTLBeta) {
			t.Fatalf("Anthropic-Beta = %q, must omit %q after payload rule removes all 1h markers", betas, claudeExtendedCacheTTLBeta)
		}
	})
}

func assertValidClaudeTTLOrdering(t *testing.T, payload []byte) {
	t.Helper()
	doc := ojson.NewDoc(payload)
	seen5m := false
	forEachClaudeCacheControlPathDoc(doc, func(path string, cc ojson.Result) bool {
		if !isValidClaudeCacheControl(cc) {
			return true
		}
		ttl := strings.TrimSpace(cc.Get("ttl").String())
		if ttl == claudeCacheControlTTL1h {
			if seen5m {
				t.Fatalf("invalid cache_control TTL order: 1h block at %s appears after a 5m block: %s", path, string(payload))
			}
		} else {
			seen5m = true
		}
		return true
	})
}

func TestClaudeExecutor_LegacyModelMixed1hToolsAnd5mSystem_Issue8737(t *testing.T) {
	payload := []byte(`{
		"model": "claude-sonnet-4-5",
		"tools": [{"name": "get_weather", "description": "Get weather", "input_schema": {"type": "object"}, "cache_control": {"type": "ephemeral", "ttl": "1h"}}],
		"system": [{"type": "text", "text": "caller system", "cache_control": {"type": "ephemeral", "ttl": "5m"}}],
		"messages": [{"role": "user", "content": "hello"}]
	}`)

	for _, stream := range []bool{false, true} {
		mode := "execute"
		if stream {
			mode = "stream"
		}
		t.Run(mode, func(t *testing.T) {
			auth := directClaudeOAuthAuth()
			auth.Attributes["base_url"] = "https://api.anthropic.com"

			seenBody, seenHeaders := runClaudeIssue8737Request(t, &config.Config{}, auth, "claude-sonnet-4-5", payload, stream)

			assertValidClaudeTTLOrdering(t, seenBody)
			if got := ojson.GetBytes(seenBody, "tools.0.cache_control.ttl").String(); got != "1h" {
				t.Fatalf("tools.0.cache_control.ttl = %q, want 1h: %s", got, string(seenBody))
			}
			if got := ojson.GetBytes(seenBody, "system.1.cache_control.ttl").String(); got != "1h" {
				t.Fatalf("system.1.cache_control.ttl = %q, want 1h: %s", got, string(seenBody))
			}
			foundReminder5m := false
			for _, block := range ojson.GetBytes(seenBody, "messages.0.content").Array() {
				if strings.Contains(block.Get("text").String(), "caller system") {
					if got := block.Get("cache_control.ttl").String(); got != "5m" {
						t.Fatalf("relocated legacy system reminder cache_control.ttl = %q, want 5m: %s", got, block.Raw)
					}
					foundReminder5m = true
				}
			}
			if !foundReminder5m {
				t.Fatalf("expected relocated legacy system reminder with ttl=5m in messages.0.content: %s", string(seenBody))
			}
			if betas := helps.HeaderValueCaseInsensitive(seenHeaders, "Anthropic-Beta"); !strings.Contains(betas, claudeExtendedCacheTTLBeta) {
				t.Fatalf("Anthropic-Beta = %q, must retain %q when tools carry 1h ttl", betas, claudeExtendedCacheTTLBeta)
			}
		})
	}
}

func assertNoStrayBlockTTLField(t *testing.T, payload []byte) {
	t.Helper()
	for _, block := range ojson.GetBytes(payload, "system").Array() {
		if block.Get("ttl").Exists() {
			t.Fatalf("system block must not carry stray top-level ttl field: %s", block.Raw)
		}
	}
	for _, msg := range ojson.GetBytes(payload, "messages").Array() {
		for _, block := range msg.Get("content").Array() {
			if block.Get("ttl").Exists() {
				t.Fatalf("message content block must not carry stray top-level ttl field: %s", block.Raw)
			}
		}
	}
}

func TestClaudeExecutor_LegacyModelMixed1hSystemAnd5mUserUnder5mDefault_Issue8737(t *testing.T) {
	cfg5m := &config.Config{
		Claude: config.ClaudeConfig{
			Cloak: config.ClaudeCloakDefaults{CacheTTL: config.ClaudeCloakCacheTTL5m},
		},
	}
	payload := []byte(`{
		"model": "claude-sonnet-4-5",
		"system": [{"type": "text", "text": "caller system", "cache_control": {"type": "ephemeral", "ttl": "1h"}}],
		"messages": [{"role": "user", "content": [{"type": "text", "text": "first user", "cache_control": {"type": "ephemeral", "ttl": "5m"}}]}]
	}`)

	for _, stream := range []bool{false, true} {
		mode := "execute"
		if stream {
			mode = "stream"
		}
		t.Run(mode, func(t *testing.T) {
			auth := directClaudeOAuthAuth()
			auth.Attributes["base_url"] = "https://api.anthropic.com"

			seenBody, seenHeaders := runClaudeIssue8737Request(t, cfg5m, auth, "claude-sonnet-4-5", payload, stream)

			assertValidClaudeTTLOrdering(t, seenBody)
			assertNoStrayBlockTTLField(t, seenBody)
			if got := ojson.GetBytes(seenBody, "system.1.cache_control.ttl").String(); got != "1h" {
				t.Fatalf("system.1.cache_control.ttl = %q, want 1h ahead of caller 1h system block: %s", got, string(seenBody))
			}

			foundReminder1h := false
			foundFirstUser5m := false
			for _, block := range ojson.GetBytes(seenBody, "messages.0.content").Array() {
				text := block.Get("text").String()
				if strings.Contains(text, "caller system") {
					if got := block.Get("cache_control.ttl").String(); got != "1h" {
						t.Fatalf("relocated legacy system reminder cache_control.ttl = %q, want 1h: %s", got, block.Raw)
					}
					foundReminder1h = true
				}
				if text == "first user" {
					if got := block.Get("cache_control.ttl").String(); got != "5m" {
						t.Fatalf("first user block cache_control.ttl = %q, want 5m preserved: %s", got, block.Raw)
					}
					foundFirstUser5m = true
				}
			}
			if !foundReminder1h {
				t.Fatalf("relocated legacy 1h system reminder not found: %s", string(seenBody))
			}
			if !foundFirstUser5m {
				t.Fatalf("first user 5m block not found: %s", string(seenBody))
			}
			if betas := helps.HeaderValueCaseInsensitive(seenHeaders, "Anthropic-Beta"); !strings.Contains(betas, claudeExtendedCacheTTLBeta) {
				t.Fatalf("Anthropic-Beta = %q, must include %q when relocated legacy system carries 1h", betas, claudeExtendedCacheTTLBeta)
			}
		})
	}
}

func TestClaudeExecutor_ModernModelRelocated1hSystemWith5mFirstUser_Issue8737(t *testing.T) {
	tests := []struct {
		name             string
		cfg              *config.Config
		payload          string
		wantFirstUserTTL string
		wantSecondUser5m bool
		wantSystem1TTL   string
		wantNoMidSysTurn bool
	}{
		{
			name: "single turn default mode",
			cfg:  &config.Config{},
			payload: `{
				"model": "claude-sonnet-5",
				"system": [{"type": "text", "text": "caller system", "cache_control": {"type": "ephemeral", "ttl": "1h"}}],
				"messages": [
					{"role": "user", "content": [{"type": "text", "text": "first user", "cache_control": {"type": "ephemeral", "ttl": "5m"}}]}
				]
			}`,
			wantFirstUserTTL: "5m",
			wantSystem1TTL:   "1h",
			wantNoMidSysTurn: true,
		},
		{
			name: "single turn explicit mode",
			cfg:  &config.Config{},
			payload: `{
				"model": "claude-sonnet-5",
				"prompt_cache_options": {"mode": "explicit"},
				"system": [{"type": "text", "text": "caller system", "cache_control": {"type": "ephemeral", "ttl": "1h"}}],
				"messages": [
					{"role": "user", "content": [{"type": "text", "text": "first user", "cache_control": {"type": "ephemeral", "ttl": "5m"}}]}
				]
			}`,
			wantFirstUserTTL: "5m",
			wantNoMidSysTurn: true,
		},
		{
			name: "single turn explicit mode with bare 5m first user",
			cfg:  &config.Config{},
			payload: `{
				"model": "claude-sonnet-5",
				"prompt_cache_options": {"mode": "explicit"},
				"system": [{"type": "text", "text": "caller system", "cache_control": {"type": "ephemeral", "ttl": "1h"}}],
				"messages": [
					{"role": "user", "content": [{"type": "text", "text": "first user", "cache_control": {"type": "ephemeral"}}]}
				]
			}`,
			wantFirstUserTTL: "",
			wantNoMidSysTurn: true,
		},
		{
			name: "multi turn default mode",
			cfg:  &config.Config{},
			payload: `{
				"model": "claude-sonnet-5",
				"system": [{"type": "text", "text": "caller system", "cache_control": {"type": "ephemeral", "ttl": "1h"}}],
				"messages": [
					{"role": "user", "content": [{"type": "text", "text": "first user", "cache_control": {"type": "ephemeral", "ttl": "5m"}}]},
					{"role": "assistant", "content": "ack"},
					{"role": "user", "content": [{"type": "text", "text": "second user", "cache_control": {"type": "ephemeral", "ttl": "5m"}}]}
				]
			}`,
			wantFirstUserTTL: "5m",
			wantSecondUser5m: true,
			wantSystem1TTL:   "1h",
			wantNoMidSysTurn: true,
		},
		{
			name: "multi turn cloak.cache-ttl=5m",
			cfg: &config.Config{
				Claude: config.ClaudeConfig{
					Cloak: config.ClaudeCloakDefaults{CacheTTL: config.ClaudeCloakCacheTTL5m},
				},
			},
			payload: `{
				"model": "claude-sonnet-5",
				"system": [{"type": "text", "text": "caller system", "cache_control": {"type": "ephemeral", "ttl": "1h"}}],
				"messages": [
					{"role": "user", "content": [{"type": "text", "text": "first user", "cache_control": {"type": "ephemeral", "ttl": "5m"}}]},
					{"role": "assistant", "content": "ack"},
					{"role": "user", "content": [{"type": "text", "text": "second user", "cache_control": {"type": "ephemeral", "ttl": "5m"}}]}
				]
			}`,
			wantFirstUserTTL: "5m",
			wantSecondUser5m: true,
			wantSystem1TTL:   "1h",
			wantNoMidSysTurn: true,
		},
	}

	for _, tc := range tests {
		for _, stream := range []bool{false, true} {
			mode := "execute"
			if stream {
				mode = "stream"
			}
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				auth := directClaudeOAuthAuth()
				auth.Attributes["base_url"] = "https://api.anthropic.com"

				seenBody, seenHeaders := runClaudeIssue8737Request(t, tc.cfg, auth, "claude-sonnet-5", []byte(tc.payload), stream)

				assertValidClaudeTTLOrdering(t, seenBody)
				assertNoStrayBlockTTLField(t, seenBody)
				if tc.wantSystem1TTL != "" {
					if got := ojson.GetBytes(seenBody, "system.1.cache_control.ttl").String(); got != tc.wantSystem1TTL {
						t.Fatalf("system.1.cache_control.ttl = %q, want %q: %s", got, tc.wantSystem1TTL, string(seenBody))
					}
				}

				foundSystem1h := false
				foundFirstUser := false
				foundSecondUser5m := false
				for _, msg := range ojson.GetBytes(seenBody, "messages").Array() {
					role := msg.Get("role").String()
					if tc.wantNoMidSysTurn && role == "system" {
						t.Fatalf("expected system block to be prepended ahead of first user 5m block instead of mid-conversation role=system: %s", string(seenBody))
					}
					for _, block := range msg.Get("content").Array() {
						text := block.Get("text").String()
						if strings.Contains(text, "caller system") {
							if got := block.Get("cache_control.ttl").String(); got != "1h" {
								t.Fatalf("relocated system block ttl = %q, want 1h: %s", got, string(seenBody))
							}
							foundSystem1h = true
						}
						if role == "user" && text == "first user" {
							if !block.Get("cache_control").Exists() {
								t.Fatalf("first user block lost cache_control: %s", block.Raw)
							}
							if got := block.Get("cache_control.ttl").String(); got != tc.wantFirstUserTTL {
								t.Fatalf("first user block ttl = %q, want %q (must not upgrade caller 5m to 1h): %s", got, tc.wantFirstUserTTL, string(seenBody))
							}
							foundFirstUser = true
						}
						if role == "user" && text == "second user" {
							if got := block.Get("cache_control.ttl").String(); got != "5m" {
								t.Fatalf("second user block ttl = %q, want 5m: %s", got, string(seenBody))
							}
							foundSecondUser5m = true
						}
					}
				}
				if !foundSystem1h {
					t.Fatalf("relocated 1h system block not found: %s", string(seenBody))
				}
				if !foundFirstUser {
					t.Fatalf("first user block not found: %s", string(seenBody))
				}
				if tc.wantSecondUser5m && !foundSecondUser5m {
					t.Fatalf("second user 5m block not found: %s", string(seenBody))
				}
				if betas := helps.HeaderValueCaseInsensitive(seenHeaders, "Anthropic-Beta"); !strings.Contains(betas, claudeExtendedCacheTTLBeta) {
					t.Fatalf("Anthropic-Beta = %q, must include %q when relocated system carries 1h", betas, claudeExtendedCacheTTLBeta)
				}
			})
		}
	}
}

func TestClaudeExecutor_NewThreadOmitsProxyExtendedCacheTTLWhen5m_Issue8737(t *testing.T) {
	cfg5m := &config.Config{
		Claude: config.ClaudeConfig{
			Cloak: config.ClaudeCloakDefaults{CacheTTL: config.ClaudeCloakCacheTTL5m},
		},
	}

	t.Run("new thread without caller extended-cache-ttl omits proxy-added beta", func(t *testing.T) {
		auth := directClaudeOAuthAuth()
		auth.Attributes["base_url"] = "https://api.anthropic.com"
		payload := []byte(`{"model":"claude-sonnet-5","thread":{},"system":[{"type":"text","text":"caller system"}],"messages":[{"role":"user","content":"hello"}]}`)
		headers := http.Header{"Anthropic-Beta": {"message-threads-2026-04-01"}}

		seenBody, seenHeaders := runClaudeIssue8737RequestWithExecutor(t, NewClaudeExecutor(cfg5m), auth, "claude-sonnet-5", payload, headers, false)
		if helps.ClaudePayloadHas1hTTL(seenBody) {
			t.Fatalf("expected no 1h TTL under cloak.cache-ttl=5m: %s", string(seenBody))
		}
		betas := helps.HeaderValueCaseInsensitive(seenHeaders, "Anthropic-Beta")
		if strings.Contains(betas, claudeExtendedCacheTTLBeta) {
			t.Fatalf("Anthropic-Beta = %q, must omit proxy-added %q on new 5m thread", betas, claudeExtendedCacheTTLBeta)
		}
		if !strings.Contains(betas, "message-threads-2026-04-01") {
			t.Fatalf("Anthropic-Beta = %q, must keep caller thread beta", betas)
		}
	})

	t.Run("new thread with caller-declared extended-cache-ttl keeps caller capability", func(t *testing.T) {
		auth := directClaudeOAuthAuth()
		auth.Attributes["base_url"] = "https://api.anthropic.com"
		payload := []byte(`{"model":"claude-sonnet-5","thread":{},"system":[{"type":"text","text":"caller system"}],"messages":[{"role":"user","content":"hello"}]}`)
		headers := http.Header{"Anthropic-Beta": {"message-threads-2026-04-01," + claudeExtendedCacheTTLBeta}}

		_, seenHeaders := runClaudeIssue8737RequestWithExecutor(t, NewClaudeExecutor(cfg5m), auth, "claude-sonnet-5", payload, headers, false)
		betas := helps.HeaderValueCaseInsensitive(seenHeaders, "Anthropic-Beta")
		if !strings.Contains(betas, claudeExtendedCacheTTLBeta) {
			t.Fatalf("Anthropic-Beta = %q, must preserve caller-declared %q for new thread", betas, claudeExtendedCacheTTLBeta)
		}
	})

	t.Run("continuing bound thread preserves previously bound extended-cache-ttl", func(t *testing.T) {
		auth := directClaudeOAuthAuth()
		auth.Attributes["base_url"] = "https://api.anthropic.com"
		exec := NewClaudeExecutor(&config.Config{})
		headers := http.Header{"Anthropic-Beta": {"message-threads-2026-04-01"}}

		// First turn binds 1h + extended-cache-ttl to msg_8737.
		turn1 := []byte(`{"model":"claude-sonnet-5","thread":{},"system":[{"type":"text","text":"caller system"}],"messages":[{"role":"user","content":"turn 1"}]}`)
		_, h1 := runClaudeIssue8737RequestWithExecutor(t, exec, auth, "claude-sonnet-5", turn1, headers, false)
		if betas := helps.HeaderValueCaseInsensitive(h1, "Anthropic-Beta"); !strings.Contains(betas, claudeExtendedCacheTTLBeta) {
			t.Fatalf("turn 1 Anthropic-Beta = %q, want %q bound on 1h thread", betas, claudeExtendedCacheTTLBeta)
		}

		// Second turn continues msg_8737 with explicit 5m body -> must preserve bound thread capability.
		turn2 := []byte(`{"model":"claude-sonnet-5","thread":{"previous_message_id":"msg_8737"},"messages":[{"role":"user","content":[{"type":"text","text":"turn 2","cache_control":{"type":"ephemeral","ttl":"5m"}}]}]}`)
		_, h2 := runClaudeIssue8737RequestWithExecutor(t, exec, auth, "claude-sonnet-5", turn2, headers, false)
		if betas := helps.HeaderValueCaseInsensitive(h2, "Anthropic-Beta"); !strings.Contains(betas, claudeExtendedCacheTTLBeta) {
			t.Fatalf("turn 2 Anthropic-Beta = %q, must preserve bound thread capability %q", betas, claudeExtendedCacheTTLBeta)
		}
	})
}

func TestClaudeExecutor_NonCloakedAPIKeyUnaffectedByCloakCacheTTLAndBetaFilter_Issue8737(t *testing.T) {
	t.Run("global cloak.cache-ttl=1h does not upgrade non-cloaked API key default 5m breakpoints", func(t *testing.T) {
		cfg := &config.Config{
			Claude: config.ClaudeConfig{
				Cloak: config.ClaudeCloakDefaults{CacheTTL: config.ClaudeCloakCacheTTL1h},
			},
			ClaudeKey: []config.ClaudeKey{{
				APIKey:  "sk-ant-api03-non-cloaked",
				BaseURL: "https://api.anthropic.com",
			}},
		}
		auth := &cliproxyauth.Auth{
			ID:       "claude-api-key-non-cloaked",
			Provider: "claude",
			Attributes: map[string]string{
				"api_key":  "sk-ant-api03-non-cloaked",
				"base_url": "https://api.anthropic.com",
			},
		}
		payload := []byte(`{"model":"claude-sonnet-5","system":[{"type":"text","text":"caller system"}],"messages":[{"role":"user","content":"hello"}]}`)

		seenBody, seenHeaders := runClaudeIssue8737Request(t, cfg, auth, "claude-sonnet-5", payload, false)
		if helps.ClaudePayloadHas1hTTL(seenBody) {
			t.Fatalf("non-cloaked API key request must not be upgraded to 1h by cloak.cache-ttl: %s", string(seenBody))
		}
		if betas := helps.HeaderValueCaseInsensitive(seenHeaders, "Anthropic-Beta"); strings.Contains(betas, claudeExtendedCacheTTLBeta) {
			t.Fatalf("non-cloaked API key Anthropic-Beta = %q, must not inject %q", betas, claudeExtendedCacheTTLBeta)
		}
	})

	t.Run("non-cloaked API key caller-declared extended-cache-ttl beta is preserved", func(t *testing.T) {
		cfg := &config.Config{
			Claude: config.ClaudeConfig{
				Cloak: config.ClaudeCloakDefaults{CacheTTL: config.ClaudeCloakCacheTTL5m},
			},
			ClaudeKey: []config.ClaudeKey{{
				APIKey:  "sk-ant-api03-non-cloaked-beta",
				BaseURL: "https://api.anthropic.com",
			}},
		}
		auth := &cliproxyauth.Auth{
			ID:       "claude-api-key-non-cloaked-beta",
			Provider: "claude",
			Attributes: map[string]string{
				"api_key":  "sk-ant-api03-non-cloaked-beta",
				"base_url": "https://api.anthropic.com",
			},
		}
		payload := []byte(`{"model":"claude-sonnet-5","system":[{"type":"text","text":"caller system"}],"messages":[{"role":"user","content":"hello"}]}`)
		headers := http.Header{"Anthropic-Beta": {claudeExtendedCacheTTLBeta}}

		_, seenHeaders := runClaudeIssue8737RequestWithExecutor(t, NewClaudeExecutor(cfg), auth, "claude-sonnet-5", payload, headers, false)
		if betas := helps.HeaderValueCaseInsensitive(seenHeaders, "Anthropic-Beta"); !strings.Contains(betas, claudeExtendedCacheTTLBeta) {
			t.Fatalf("non-cloaked API key Anthropic-Beta = %q, must preserve caller-declared %q", betas, claudeExtendedCacheTTLBeta)
		}
	})

	t.Run("fingerprint-profile claude-code-cli with cloak.mode=never is not stripped by cloaked beta filter", func(t *testing.T) {
		cfg := &config.Config{
			Claude: config.ClaudeConfig{
				Cloak: config.ClaudeCloakDefaults{CacheTTL: config.ClaudeCloakCacheTTL5m},
			},
			ClaudeKey: []config.ClaudeKey{{
				APIKey:             "sk-ant-api03-cli-fp-never-cloak",
				BaseURL:            "https://gateway.example.com",
				FingerprintProfile: config.ClaudeFingerprintProfileClaudeCodeCLI,
				Cloak:              &config.CloakConfig{Mode: "never"},
			}},
		}
		auth := &cliproxyauth.Auth{
			ID:       "claude-api-key-cli-fp-never-cloak",
			Provider: "claude",
			Attributes: map[string]string{
				"api_key":  "sk-ant-api03-cli-fp-never-cloak",
				"base_url": "https://gateway.example.com",
			},
		}
		payload := []byte(`{"model":"claude-sonnet-5","system":[{"type":"text","text":"caller system"}],"messages":[{"role":"user","content":[{"type":"text","text":"hello","cache_control":{"type":"ephemeral","ttl":"5m"}}]}]}`)
		headers := http.Header{"Anthropic-Beta": {claudeExtendedCacheTTLBeta}}

		_, seenHeaders := runClaudeIssue8737RequestWithExecutor(t, NewClaudeExecutor(cfg), auth, "claude-sonnet-5", payload, headers, false)
		if betas := helps.HeaderValueCaseInsensitive(seenHeaders, "Anthropic-Beta"); !strings.Contains(betas, claudeExtendedCacheTTLBeta) {
			t.Fatalf("non-cloaked CLI fingerprint Anthropic-Beta = %q, must preserve caller-declared %q when cloak.mode=never", betas, claudeExtendedCacheTTLBeta)
		}
	})
}

func TestClaudeExecutor_EvictedExplicit5mBreakpointDoesNotUpgradeTo1h_Issue8737(t *testing.T) {
	payload := []byte(`{
		"model": "claude-sonnet-5",
		"tools": [
			{"name": "tool_a", "description": "A", "input_schema": {"type": "object"}, "cache_control": {"type": "ephemeral", "ttl": "5m"}},
			{"name": "tool_b", "description": "B", "input_schema": {"type": "object"}, "cache_control": {"type": "ephemeral"}},
			{"name": "tool_c", "description": "C", "input_schema": {"type": "object"}, "cache_control": {"type": "ephemeral"}}
		],
		"messages": [{"role": "user", "content": "hello"}]
	}`)

	for _, stream := range []bool{false, true} {
		mode := "execute"
		if stream {
			mode = "stream"
		}
		t.Run(mode, func(t *testing.T) {
			auth := directClaudeOAuthAuth()
			auth.Attributes["base_url"] = "https://api.anthropic.com"

			seenBody, seenHeaders := runClaudeIssue8737Request(t, &config.Config{}, auth, "claude-sonnet-5", payload, stream)

			if count := countCacheControls(seenBody); count != 4 {
				t.Fatalf("cache_control count = %d, want 4 after eviction: %s", count, string(seenBody))
			}
			if helps.ClaudePayloadHas1hTTL(seenBody) {
				t.Fatalf("evicting tools[0] explicit 5m breakpoint must not upgrade remaining breakpoints to 1h: %s", string(seenBody))
			}
			if betas := helps.HeaderValueCaseInsensitive(seenHeaders, "Anthropic-Beta"); strings.Contains(betas, claudeExtendedCacheTTLBeta) {
				t.Fatalf("Anthropic-Beta = %q, must omit %q when all remaining breakpoints are 5m", betas, claudeExtendedCacheTTLBeta)
			}
		})
	}
}

func TestClaudeExecutor_CloakedAPIKeyKeepsTopLevel1hSystemWith5mFirstUser_Issue8737(t *testing.T) {
	payload := []byte(`{
		"model": "claude-sonnet-5",
		"system": [{"type": "text", "text": "caller system", "cache_control": {"type": "ephemeral", "ttl": "1h"}}],
		"messages": [{"role": "user", "content": [{"type": "text", "text": "first user", "cache_control": {"type": "ephemeral", "ttl": "5m"}}]}]
	}`)

	for _, stream := range []bool{false, true} {
		mode := "execute"
		if stream {
			mode = "stream"
		}
		t.Run("messages/"+mode, func(t *testing.T) {
			cfg := &config.Config{
				ClaudeKey: []config.ClaudeKey{{
					APIKey:  "sk-ant-api03-cloaked-top-level",
					BaseURL: "https://api.anthropic.com",
					Cloak:   &config.CloakConfig{Mode: "always"},
				}},
			}
			auth := &cliproxyauth.Auth{
				ID:       "claude-api-key-cloaked-top-level",
				Provider: "claude",
				Attributes: map[string]string{
					"api_key":  "sk-ant-api03-cloaked-top-level",
					"base_url": "https://api.anthropic.com",
				},
			}

			seenBody, seenHeaders := runClaudeIssue8737Request(t, cfg, auth, "claude-sonnet-5", payload, stream)

			assertValidClaudeTTLOrdering(t, seenBody)
			assertNoStrayBlockTTLField(t, seenBody)

			// Caller system must remain in top-level system (not demoted into messages.0).
			systemBlocks := ojson.GetBytes(seenBody, "system").Array()
			foundTopLevelSystem1h := false
			for _, block := range systemBlocks {
				if block.Get("text").String() == "caller system" {
					if got := block.Get("cache_control.ttl").String(); got != "1h" {
						t.Fatalf("top-level caller system ttl = %q, want 1h: %s", got, string(seenBody))
					}
					foundTopLevelSystem1h = true
				}
			}
			if !foundTopLevelSystem1h {
				t.Fatalf("expected caller system to remain in top-level system for cloaked API key: %s", string(seenBody))
			}

			foundFirstUser5m := false
			for _, block := range ojson.GetBytes(seenBody, "messages.0.content").Array() {
				text := block.Get("text").String()
				if strings.Contains(text, "caller system") {
					t.Fatalf("caller system must not be demoted to messages.0 <system-reminder> when keepCallerSystemTopLevel applies: %s", string(seenBody))
				}
				if text == "first user" {
					if got := block.Get("cache_control.ttl").String(); got != "5m" {
						t.Fatalf("first user ttl = %q, want 5m: %s", got, string(seenBody))
					}
					foundFirstUser5m = true
				}
			}
			if !foundFirstUser5m {
				t.Fatalf("first user 5m block not found: %s", string(seenBody))
			}
			if betas := helps.HeaderValueCaseInsensitive(seenHeaders, "Anthropic-Beta"); !strings.Contains(betas, claudeExtendedCacheTTLBeta) {
				t.Fatalf("Anthropic-Beta = %q, must include %q when top-level system carries 1h", betas, claudeExtendedCacheTTLBeta)
			}
		})
	}

	t.Run("count_tokens", func(t *testing.T) {
		out := relocateClaudeSystemPromptForCountTokensWithPolicy(payload, false, false, true)
		if got := ojson.GetBytes(out, "system.0.text").String(); got != "caller system" {
			t.Fatalf("count_tokens system.0.text = %q, want caller system retained at top-level: %s", got, string(out))
		}
		if got := ojson.GetBytes(out, "system.0.cache_control.ttl").String(); got != "1h" {
			t.Fatalf("count_tokens system.0.cache_control.ttl = %q, want 1h: %s", got, string(out))
		}
		for _, block := range ojson.GetBytes(out, "messages.0.content").Array() {
			if strings.Contains(block.Get("text").String(), "caller system") {
				t.Fatalf("count_tokens must not demote caller system into messages.0 when keepCallerSystemTopLevel applies: %s", string(out))
			}
		}
		if got := ojson.GetBytes(out, "messages.0.content.0.cache_control.ttl").String(); got != "5m" {
			t.Fatalf("count_tokens messages.0 first user ttl = %q, want 5m: %s", got, string(out))
		}
	})
}
