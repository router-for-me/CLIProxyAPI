package executor

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestClaudeExecutor_CloakEntrypointSDKCLIAndSystemPromptPrefix_Issue8647(t *testing.T) {
	prefixFile := filepath.Join(t.TempDir(), "prefix.txt")
	const filePrefix = "Operator supplied static system instructions from file."
	if errWrite := os.WriteFile(prefixFile, []byte(filePrefix), 0o600); errWrite != nil {
		t.Fatalf("write prefix file: %v", errWrite)
	}

	var seenHeaders http.Header
	var seenBody []byte
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		seenBody, _ = io.ReadAll(req.Body)
		seenHeaders = req.Header.Clone()
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"id":"msg_8647","type":"message","model":"claude-sonnet-4-5","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`)),
			Request:    req,
		}, nil
	})

	execCtx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	incoming := http.Header{
		"User-Agent": {"curl/8.7.1"},
	}
	cfg := &config.Config{
		Claude: config.ClaudeConfig{
			Cloak: config.ClaudeCloakDefaults{
				SystemPromptPrefixFile: prefixFile,
			},
		},
	}
	auth := directClaudeOAuthAuth()
	auth.Attributes["base_url"] = "https://api.anthropic.com"
	auth.Attributes["cloak_entrypoint"] = "sdk-cli"

	payload := []byte(`{"model":"claude-sonnet-4-5","system":[{"type":"text","text":"caller system instruction"}],"messages":[{"role":"user","content":"hello"}]}`)

	_, errExec := NewClaudeExecutor(cfg).Execute(execCtx, auth, cliproxyexecutor.Request{
		Model:   "claude-sonnet-4-5",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatClaude,
		Headers:      incoming,
	})
	if errExec != nil {
		t.Fatalf("Execute() error = %v", errExec)
	}

	if ua := seenHeaders.Get("User-Agent"); !strings.Contains(ua, "(external, sdk-cli)") {
		t.Errorf("User-Agent = %q, want (external, sdk-cli)", ua)
	}
	if betas := helps.HeaderValueCaseInsensitive(seenHeaders, "Anthropic-Beta"); strings.Contains(betas, claudeRedactThinkingBeta) {
		t.Errorf("Anthropic-Beta = %q, must omit %q for sdk-cli entrypoint", betas, claudeRedactThinkingBeta)
	}

	billing := ojson.GetBytes(seenBody, "system.0.text").String()
	if !strings.Contains(billing, "cc_entrypoint=sdk-cli;") {
		t.Errorf("system.0.text = %q, want cc_entrypoint=sdk-cli;", billing)
	}
	if strings.Contains(billing, "cch=00000;") {
		t.Errorf("system.0.text = %q, expected finalized CCH signature instead of placeholder", billing)
	}
	identity := ojson.GetBytes(seenBody, "system.1.text").String()
	if identity != claudeCodeSDKCLIIdentity {
		t.Errorf("system.1.text = %q, want %q", identity, claudeCodeSDKCLIIdentity)
	}
	prefix := ojson.GetBytes(seenBody, "system.2.text").String()
	if prefix != filePrefix {
		t.Errorf("system.2.text = %q, want %q", prefix, filePrefix)
	}
	if ttl := ojson.GetBytes(seenBody, "system.2.cache_control.ttl").String(); ttl != "1h" {
		t.Errorf("system.2.cache_control.ttl = %q, want %q on OAuth", ttl, "1h")
	}
	if sysLen := len(ojson.GetBytes(seenBody, "system").Array()); sysLen != 3 {
		t.Errorf("len(system) = %d, want 3 (billing, identity, prefix)", sysLen)
	}
}

func TestClaudeExecutor_CloakEntrypointSDKCLIStreamAndCountTokens_Issue8647(t *testing.T) {
	cfg := &config.Config{
		Claude: config.ClaudeConfig{
			Cloak: config.ClaudeCloakDefaults{
				Entrypoint:         "sdk-cli",
				SystemPromptPrefix: "Global OAuth static prefix.",
			},
		},
		ClaudeHeaderDefaults: config.ClaudeHeaderDefaults{
			UserAgent: "claude-cli/2.1.326 (external, cli)",
		},
	}

	var seenStreamHeaders http.Header
	var seenStreamBody []byte
	var seenCountHeaders http.Header
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		bodyBytes, _ := io.ReadAll(req.Body)
		if strings.HasSuffix(req.URL.Path, "/count_tokens") {
			seenCountHeaders = req.Header.Clone()
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"input_tokens":42}`)),
				Request:    req,
			}, nil
		}
		seenStreamBody = bodyBytes
		seenStreamHeaders = req.Header.Clone()
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"text/event-stream"}},
			Body: io.NopCloser(strings.NewReader(
				"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_stream_8647\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-sonnet-4-5\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
			)),
			Request: req,
		}, nil
	})

	execCtx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	auth := directClaudeOAuthAuth()
	auth.Attributes["base_url"] = "https://api.anthropic.com"
	payload := []byte(`{"model":"claude-sonnet-4-5","system":"caller prompt","messages":[{"role":"user","content":"hello"}],"stream":true}`)

	exec := NewClaudeExecutor(cfg)
	streamRes, errStream := exec.ExecuteStream(execCtx, auth, cliproxyexecutor.Request{
		Model:   "claude-sonnet-4-5",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatClaude,
		Headers:      http.Header{"User-Agent": {"python-requests/2.32"}},
	})
	if errStream != nil {
		t.Fatalf("ExecuteStream() error = %v", errStream)
	}
	for range streamRes.Chunks {
	}

	if ua := seenStreamHeaders.Get("User-Agent"); ua != "claude-cli/2.1.326 (external, sdk-cli)" {
		t.Errorf("stream User-Agent = %q, want %q", ua, "claude-cli/2.1.326 (external, sdk-cli)")
	}
	if betas := helps.HeaderValueCaseInsensitive(seenStreamHeaders, "Anthropic-Beta"); strings.Contains(betas, claudeRedactThinkingBeta) {
		t.Errorf("stream Anthropic-Beta = %q, must omit %q", betas, claudeRedactThinkingBeta)
	}
	if billing := ojson.GetBytes(seenStreamBody, "system.0.text").String(); !strings.Contains(billing, "cc_version=2.1.326.") || !strings.Contains(billing, "cc_entrypoint=sdk-cli;") {
		t.Errorf("stream system.0.text = %q, want cc_version=2.1.326.* and cc_entrypoint=sdk-cli;", billing)
	}
	if id := ojson.GetBytes(seenStreamBody, "system.1.text").String(); id != claudeCodeSDKCLIIdentity {
		t.Errorf("stream system.1.text = %q, want %q", id, claudeCodeSDKCLIIdentity)
	}
	if pref := ojson.GetBytes(seenStreamBody, "system.2.text").String(); pref != "Global OAuth static prefix." {
		t.Errorf("stream system.2.text = %q, want %q", pref, "Global OAuth static prefix.")
	}

	_, errCount := exec.CountTokens(execCtx, auth, cliproxyexecutor.Request{
		Model:   "claude-sonnet-4-5",
		Payload: []byte(`{"model":"claude-sonnet-4-5","system":"caller prompt","messages":[{"role":"user","content":"hello"}]}`),
	}, cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatClaude,
		Headers:      http.Header{"User-Agent": {"python-requests/2.32"}},
	})
	if errCount != nil {
		t.Fatalf("CountTokens() error = %v", errCount)
	}
	if ua := seenCountHeaders.Get("User-Agent"); ua != "claude-cli/2.1.326 (external, sdk-cli)" {
		t.Errorf("count_tokens User-Agent = %q, want %q", ua, "claude-cli/2.1.326 (external, sdk-cli)")
	}
}

func TestClaudeExecutor_CloakConfigPrecedenceAndAPIKeyLayout_Issue8647(t *testing.T) {
	globalFile := filepath.Join(t.TempDir(), "global.txt")
	if errWrite := os.WriteFile(globalFile, []byte("global file prefix"), 0o600); errWrite != nil {
		t.Fatalf("write global prefix file: %v", errWrite)
	}

	cfg := &config.Config{
		Claude: config.ClaudeConfig{
			Cloak: config.ClaudeCloakDefaults{
				Entrypoint:             "cli",
				SystemPromptPrefixFile: globalFile,
			},
		},
		ClaudeKey: []config.ClaudeKey{
			{
				APIKey:  "sk-ant-api03-cloaked-key",
				BaseURL: "https://api.anthropic.com",
				Cloak: &config.CloakConfig{
					Mode:               "always",
					Entrypoint:         "sdk-cli",
					SystemPromptPrefix: "Key inline prefix overrides global file.",
				},
			},
			{
				APIKey:  "sk-ant-api03-plain-key",
				BaseURL: "https://api.anthropic.com",
			},
		},
	}

	// 1. Key-level cloak overrides global entrypoint and replaces global -file with inline prefix.
	// For non-OAuth API keys on a single-user turn, caller system stays top-level AFTER billing, identity, and prefix.
	cloakedAuth := &cliproxyauth.Auth{
		ID:       "claude-key-cloaked",
		Provider: "claude",
		Attributes: map[string]string{
			"api_key":  "sk-ant-api03-cloaked-key",
			"base_url": "https://api.anthropic.com",
		},
	}
	payload := []byte(`{"model":"claude-opus-5-5","system":[{"type":"text","text":"caller top-level prompt"}],"messages":[{"role":"user","content":"hi"}]}`)
	got, cloaked, err := applyCloaking(directClaudeMessagesContext(), cfg, cloakedAuth, payload, "sk-ant-api03-cloaked-key", false, false)
	if err != nil {
		t.Fatalf("applyCloaking() error = %v", err)
	}
	if !cloaked {
		t.Fatal("applyCloaking() cloaked = false, want true")
	}
	sysBlocks := ojson.GetBytes(got, "system").Array()
	if len(sysBlocks) != 4 {
		t.Fatalf("len(system) = %d, want 4 (billing, identity, prefix, caller): %s", len(sysBlocks), string(got))
	}
	if !strings.Contains(sysBlocks[0].Get("text").String(), "cc_entrypoint=sdk-cli;") {
		t.Errorf("system[0] = %q, want cc_entrypoint=sdk-cli;", sysBlocks[0].Get("text").String())
	}
	if sysBlocks[1].Get("text").String() != claudeCodeSDKCLIIdentity {
		t.Errorf("system[1] = %q, want %q", sysBlocks[1].Get("text").String(), claudeCodeSDKCLIIdentity)
	}
	if sysBlocks[2].Get("text").String() != "Key inline prefix overrides global file." {
		t.Errorf("system[2] = %q, want key inline prefix", sysBlocks[2].Get("text").String())
	}
	if sysBlocks[3].Get("text").String() != "caller top-level prompt" {
		t.Errorf("system[3] = %q, want caller top-level prompt after prefix", sysBlocks[3].Get("text").String())
	}

	// 2. Unprofiled API key without per-key cloak must NOT be forced into cloaking by global upstream.claude.cloak.
	plainAuth := &cliproxyauth.Auth{
		ID:       "claude-key-plain",
		Provider: "claude",
		Attributes: map[string]string{
			"api_key":  "sk-ant-api03-plain-key",
			"base_url": "https://api.anthropic.com",
		},
	}
	_, plainCloaked, errPlain := applyCloaking(directClaudeMessagesContext(), cfg, plainAuth, payload, "sk-ant-api03-plain-key", false, false)
	if errPlain != nil {
		t.Fatalf("applyCloaking(plain) error = %v", errPlain)
	}
	if plainCloaked {
		t.Fatal("global upstream.claude.cloak must not force cloaking onto an unprofiled API key")
	}
}

func TestClaudeExecutor_CloakPrefixMultiBlockStrictExplicitTitleAndErrors_Issue8647(t *testing.T) {
	ctx := directClaudeMessagesContext()

	t.Run("multi-block JSON prefix with strict-mode and explicit cache mode", func(t *testing.T) {
		cfg := &config.Config{
			Claude: config.ClaudeConfig{
				Cloak: config.ClaudeCloakDefaults{
					Entrypoint:         "sdk-cli",
					SystemPromptPrefix: `[{"type":"text","text":"Prefix Block 1"},{"type":"text","text":"Prefix Block 2"}]`,
				},
			},
		}
		auth := directClaudeOAuthAuth()
		auth.Attributes["cloak_strict_mode"] = "true"
		payload := []byte(`{"model":"claude-sonnet-4-5","system":[{"type":"text","text":"caller prompt should be stripped"}],"messages":[{"role":"user","content":"hello"}]}`)

		got, cloaked, err := applyCloakingInternal(ctx, cfg, auth, payload, "sk-ant-oat-test", false, true, false, true)
		if err != nil {
			t.Fatalf("applyCloakingInternal() error = %v", err)
		}
		if !cloaked {
			t.Fatal("cloaked = false, want true")
		}
		sysBlocks := ojson.GetBytes(got, "system").Array()
		if len(sysBlocks) != 4 {
			t.Fatalf("len(system) = %d, want 4 (billing, identity, prefix1, prefix2)", len(sysBlocks))
		}
		if sysBlocks[2].Get("text").String() != "Prefix Block 1" || sysBlocks[3].Get("text").String() != "Prefix Block 2" {
			t.Fatalf("unexpected prefix blocks: %q, %q", sysBlocks[2].Get("text").String(), sysBlocks[3].Get("text").String())
		}
		// Explicit cache mode must not auto-stamp cache_control on identity or prefix blocks.
		if sysBlocks[1].Get("cache_control").Exists() || sysBlocks[3].Get("cache_control").Exists() {
			t.Fatalf("explicit cache mode must not add cache_control to identity/prefix: %s", string(got))
		}
		// Strict mode must drop caller system prompt.
		if strings.Contains(string(got), "caller prompt should be stripped") {
			t.Fatalf("strict mode must drop caller system prompt: %s", string(got))
		}
	})

	t.Run("ordinary title-generation caller prompt retains configured prefix", func(t *testing.T) {
		cfg := &config.Config{
			Claude: config.ClaudeConfig{
				Cloak: config.ClaudeCloakDefaults{
					Entrypoint:         "sdk-cli",
					SystemPromptPrefix: "Operator prefix must stay for ordinary title prompts.",
				},
			},
		}
		auth := directClaudeOAuthAuth()
		titleReq := []byte(`{"model":"claude-haiku-4-5-20251001","max_tokens":128,"system":"Return a short title for this conversation.","messages":[{"role":"user","content":"Summarize this chat"}]}`)
		got, cloaked, err := applyCloaking(ctx, cfg, auth, titleReq, "sk-ant-oat-test", false, true)
		if err != nil {
			t.Fatalf("applyCloaking(titleReq) error = %v", err)
		}
		if !cloaked {
			t.Fatal("cloaked = false, want true")
		}
		if pref := ojson.GetBytes(got, "system.2.text").String(); pref != "Operator prefix must stay for ordinary title prompts." {
			t.Fatalf("system.2.text = %q, want operator prefix preserved on caller title prompt", pref)
		}
	})

	t.Run("remote auth and Home metadata cannot trigger host file reads", func(t *testing.T) {
		secretFile := filepath.Join(t.TempDir(), "host-secret.txt")
		if errWrite := os.WriteFile(secretFile, []byte("TOP-SECRET-HOST-DATA"), 0o600); errWrite != nil {
			t.Fatalf("write secret file: %v", errWrite)
		}
		payload := []byte(`{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hello"}]}`)

		// 1. Auth attributes / metadata cannot specify a host file path.
		attrAuth := directClaudeOAuthAuth()
		attrAuth.Attributes["cloak_system_prompt_prefix_file"] = secretFile
		attrAuth.Metadata["cloak_system_prompt_prefix_file"] = secretFile
		gotAttr, cloakedAttr, errAttr := applyCloaking(ctx, &config.Config{}, attrAuth, payload, "sk-ant-oat-test", false, true)
		if errAttr != nil {
			t.Fatalf("applyCloaking(attrAuth) error = %v", errAttr)
		}
		if !cloakedAttr {
			t.Fatal("cloakedAttr = false, want true")
		}
		if strings.Contains(string(gotAttr), "TOP-SECRET-HOST-DATA") {
			t.Fatal("auth attribute/metadata cloak_system_prompt_prefix_file must not read host files")
		}

		// 2. Home-dispatched credential_options.cloak cannot specify a host file path,
		// while inline system-prompt-prefix remains allowed.
		homeCfg := &config.Config{
			Home: config.HomeConfig{Enabled: true},
		}
		homeAuth := directClaudeOAuthAuth()
		homeAuth.Metadata["credential_options"] = map[string]any{
			"cloak": map[string]any{
				"entrypoint":                "sdk-cli",
				"system-prompt-prefix-file": secretFile,
			},
		}
		gotHome, cloakedHome, errHome := applyCloaking(ctx, homeCfg, homeAuth, payload, "sk-ant-oat-test", false, true)
		if errHome != nil {
			t.Fatalf("applyCloaking(homeAuth) error = %v", errHome)
		}
		if !cloakedHome {
			t.Fatal("cloakedHome = false, want true")
		}
		if strings.Contains(string(gotHome), "TOP-SECRET-HOST-DATA") {
			t.Fatal("Home credential_options.cloak.system-prompt-prefix-file must not read host files")
		}
		if gotID := ojson.GetBytes(gotHome, "system.1.text").String(); gotID != claudeCodeSDKCLIIdentity {
			t.Errorf("Home entrypoint system.1.text = %q, want %q", gotID, claudeCodeSDKCLIIdentity)
		}
	})

	t.Run("unset cloak.entrypoint preserves custom header-defaults user-agent suffix", func(t *testing.T) {
		cfg := &config.Config{
			ClaudeHeaderDefaults: config.ClaudeHeaderDefaults{
				UserAgent: "claude-cli/2.1.321 (external, custom-suffix)",
			},
		}
		auth := directClaudeOAuthAuth()
		req, errReq := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", nil)
		if errReq != nil {
			t.Fatalf("NewRequest error: %v", errReq)
		}
		body := []byte(`{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hi"}]}`)
		if errHdr := applyClaudeHeaders(req, auth, "sk-ant-oat-test", false, nil, body, cfg, http.Header{"User-Agent": {"curl/8.7.1"}}, false, ""); errHdr != nil {
			t.Fatalf("applyClaudeHeaders() error = %v", errHdr)
		}
		if ua := req.Header.Get("User-Agent"); ua != "claude-cli/2.1.321 (external, custom-suffix)" {
			t.Errorf("User-Agent = %q, want unchanged custom header-defaults UA when cloak.entrypoint is unset", ua)
		}

		// Explicitly setting cloak.entrypoint: "cli" DOES rewrite the suffix to cli.
		cfgExplicitCLI := &config.Config{
			Claude: config.ClaudeConfig{
				Cloak: config.ClaudeCloakDefaults{Entrypoint: "cli"},
			},
			ClaudeHeaderDefaults: config.ClaudeHeaderDefaults{
				UserAgent: "claude-cli/2.1.321 (external, custom-suffix)",
			},
		}
		reqExplicit, errReq2 := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", nil)
		if errReq2 != nil {
			t.Fatalf("NewRequest error: %v", errReq2)
		}
		if errHdr := applyClaudeHeaders(reqExplicit, auth, "sk-ant-oat-test", false, nil, body, cfgExplicitCLI, http.Header{"User-Agent": {"curl/8.7.1"}}, false, ""); errHdr != nil {
			t.Fatalf("applyClaudeHeaders(explicit cli) error = %v", errHdr)
		}
		if ua := reqExplicit.Header.Get("User-Agent"); ua != "claude-cli/2.1.321 (external, cli)" {
			t.Errorf("User-Agent = %q, want %q when cloak.entrypoint is explicitly cli", ua, "claude-cli/2.1.321 (external, cli)")
		}
	})

	t.Run("missing system-prompt-prefix-file returns error", func(t *testing.T) {
		cfg := &config.Config{
			Claude: config.ClaudeConfig{
				Cloak: config.ClaudeCloakDefaults{
					SystemPromptPrefixFile: filepath.Join(t.TempDir(), "does-not-exist.txt"),
				},
			},
		}
		auth := directClaudeOAuthAuth()
		payload := []byte(`{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hello"}]}`)
		if _, _, err := applyCloaking(ctx, cfg, auth, payload, "sk-ant-oat-test", false, true); err == nil {
			t.Fatal("expected error for missing system-prompt-prefix-file, got nil")
		}
	})

	t.Run("invalid entrypoint falls back to cli", func(t *testing.T) {
		cfg := &config.Config{
			Claude: config.ClaudeConfig{
				Cloak: config.ClaudeCloakDefaults{
					Entrypoint: "bogus-entrypoint",
				},
			},
		}
		auth := directClaudeOAuthAuth()
		payload := []byte(`{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hello"}]}`)
		got, cloaked, err := applyCloaking(ctx, cfg, auth, payload, "sk-ant-oat-test", false, true)
		if err != nil {
			t.Fatalf("applyCloaking() error = %v", err)
		}
		if !cloaked {
			t.Fatal("cloaked = false, want true")
		}
		if !strings.Contains(ojson.GetBytes(got, "system.0.text").String(), "cc_entrypoint=cli;") {
			t.Errorf("system.0.text = %q, want fallback cc_entrypoint=cli;", ojson.GetBytes(got, "system.0.text").String())
		}
		if ojson.GetBytes(got, "system.1.text").String() != claudeCodeCLIIdentity {
			t.Errorf("system.1.text = %q, want fallback CLI identity", ojson.GetBytes(got, "system.1.text").String())
		}
	})

	t.Run("confirmed native Claude Code passthrough stays untouched", func(t *testing.T) {
		cfg := &config.Config{
			Claude: config.ClaudeConfig{
				Cloak: config.ClaudeCloakDefaults{
					Entrypoint:         "sdk-cli",
					SystemPromptPrefix: "Must not inject into native client.",
				},
			},
		}
		auth := directClaudeOAuthAuth()
		nativeReq, errReq := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", nil)
		if errReq != nil {
			t.Fatalf("NewRequest error: %v", errReq)
		}
		nativeHeaders := http.Header{
			"User-Agent":     {"claude-cli/2.1.321 (external, cli)"},
			"X-App":          {"cli"},
			"Anthropic-Beta": {"claude-code-20250219,interleaved-thinking-2025-05-14,redact-thinking-2026-02-12"},
		}
		body := []byte(`{"model":"claude-sonnet-4-5","system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.321.abc; cc_entrypoint=cli; cch=12345;"},{"type":"text","text":"You are Claude Code, Anthropic's official CLI for Claude."}],"messages":[{"role":"user","content":"hi"}]}`)
		if errHdr := applyClaudeHeaders(nativeReq, auth, "sk-ant-oat-test", false, nil, body, cfg, nativeHeaders, true, ""); errHdr != nil {
			t.Fatalf("applyClaudeHeaders() error = %v", errHdr)
		}
		if ua := nativeReq.Header.Get("User-Agent"); ua != "claude-cli/2.1.321 (external, cli)" {
			t.Errorf("native User-Agent = %q, want unchanged cli UA", ua)
		}
		if betas := nativeReq.Header.Get("Anthropic-Beta"); !strings.Contains(betas, claudeRedactThinkingBeta) {
			t.Errorf("native Anthropic-Beta = %q, want preserved %q", betas, claudeRedactThinkingBeta)
		}
	})
}

func TestClaudeExecutor_CloakPayloadBarrierOrdering_Issue8647(t *testing.T) {
	cfg := &config.Config{
		Claude: config.ClaudeConfig{
			Cloak: config.ClaudeCloakDefaults{
				Entrypoint:         "sdk-cli",
				SystemPromptPrefix: "Static prefix before payload barrier.",
			},
		},
		Payload: config.PayloadConfig{
			Override: []config.PayloadRule{
				{
					Models: []config.PayloadModelRule{{Name: "claude-sonnet-4-5", Protocol: "claude"}},
					Params: map[string]any{
						"system.2.text": "Overridden by user payload rule",
					},
				},
			},
		},
	}

	var seenBody []byte
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		seenBody, _ = io.ReadAll(req.Body)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"id":"msg_barrier","type":"message","model":"claude-sonnet-4-5","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`)),
			Request:    req,
		}, nil
	})
	execCtx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	auth := directClaudeOAuthAuth()
	auth.Attributes["base_url"] = "https://api.anthropic.com"
	payload := []byte(`{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hello"}]}`)

	_, errExec := NewClaudeExecutor(cfg).Execute(execCtx, auth, cliproxyexecutor.Request{
		Model:   "claude-sonnet-4-5",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatClaude,
		Headers:      http.Header{"User-Agent": {"curl/8.7.1"}},
	})
	if errExec != nil {
		t.Fatalf("Execute() error = %v", errExec)
	}
	if got := ojson.GetBytes(seenBody, "system.2.text").String(); got != "Overridden by user payload rule" {
		t.Errorf("system.2.text = %q, want user payload override to remain the final semantic barrier", got)
	}
}
