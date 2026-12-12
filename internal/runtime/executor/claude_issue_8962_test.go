package executor

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func boolPtr8962(v bool) *bool { return &v }

func newClaudeOAuthAuthForIssue8962(id string, attrs map[string]string, metadata map[string]any) *cliproxyauth.Auth {
	baseAttrs := map[string]string{
		"base_url": "https://api.anthropic.com",
	}
	for k, v := range attrs {
		baseAttrs[k] = v
	}
	baseMeta := map[string]any{
		"access_token": "sk-ant-oat01-issue8962-token",
		"account_uuid": "11111111-2222-4333-8444-555555555555",
		"device_id":    "0000000000000000000000000000000000000000000000000000000000000000",
	}
	for k, v := range metadata {
		baseMeta[k] = v
	}
	return &cliproxyauth.Auth{
		ID:         id,
		Provider:   "claude",
		Attributes: baseAttrs,
		Metadata:   baseMeta,
	}
}

func runClaudeIssue8962MessagesRequest(
	t *testing.T,
	exec *ClaudeExecutor,
	auth *cliproxyauth.Auth,
	sourceFormat sdktranslator.Format,
	model string,
	payload []byte,
	stream bool,
) []byte {
	t.Helper()
	var seenBody []byte
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		seenBody, _ = io.ReadAll(req.Body)
		if stream || ojson.GetBytes(seenBody, "stream").Bool() {
			sse := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_8962\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"" + model + "\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n" +
				"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
				"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\n" +
				"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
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
			Body:       io.NopCloser(strings.NewReader(`{"id":"msg_8962","type":"message","model":"` + model + `","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`)),
			Request:    req,
		}, nil
	})
	execCtx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	headers := http.Header{
		"User-Agent":         {"custom-agent/1.0"},
		"X-Session-Affinity": {"session-issue-8962"},
	}
	req := cliproxyexecutor.Request{
		Model:   model,
		Payload: payload,
	}
	opts := cliproxyexecutor.Options{
		SourceFormat:    sourceFormat,
		OriginalRequest: payload,
		Headers:         headers,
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
		return seenBody
	}
	if _, errExec := exec.Execute(execCtx, auth, req, opts); errExec != nil {
		t.Fatalf("Execute() error = %v", errExec)
	}
	return seenBody
}

func runClaudeIssue8962CountTokensRequest(
	t *testing.T,
	exec *ClaudeExecutor,
	auth *cliproxyauth.Auth,
	sourceFormat sdktranslator.Format,
	model string,
	payload []byte,
) []byte {
	t.Helper()
	var seenBody []byte
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		seenBody, _ = io.ReadAll(req.Body)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"input_tokens":1234}`)),
			Request:    req,
		}, nil
	})
	execCtx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	req := cliproxyexecutor.Request{
		Model:   model,
		Payload: payload,
	}
	opts := cliproxyexecutor.Options{
		SourceFormat:    sourceFormat,
		OriginalRequest: payload,
		Headers: http.Header{
			"User-Agent": {"custom-agent/1.0"},
		},
	}
	if _, errCount := exec.CountTokens(execCtx, auth, req, opts); errCount != nil {
		t.Fatalf("CountTokens() error = %v", errCount)
	}
	return seenBody
}

func TestClaudeExecutor_CallerSystemAsReminder_KeepsPrefixStableAcrossTurn1AndTurn2_Issue8962(t *testing.T) {
	const model = "claude-sonnet-5-5"
	const callerPrompt = "You are a domain specialist. Follow every formatting rule carefully."

	turn1OpenAI := []byte(`{
		"model": "claude-sonnet-5-5",
		"stream": true,
		"tools": [{"type":"function","function":{"name":"lookup_doc","description":"Look up documentation","parameters":{"type":"object","properties":{"q":{"type":"string"}}}}}],
		"messages": [
			{"role":"system","content":"` + callerPrompt + `"},
			{"role":"user","content":"question 1"}
		]
	}`)
	turn2OpenAI := []byte(`{
		"model": "claude-sonnet-5-5",
		"stream": true,
		"tools": [{"type":"function","function":{"name":"lookup_doc","description":"Look up documentation","parameters":{"type":"object","properties":{"q":{"type":"string"}}}}}],
		"messages": [
			{"role":"system","content":"` + callerPrompt + `"},
			{"role":"user","content":"question 1"},
			{"role":"assistant","content":"reply 1"},
			{"role":"user","content":"question 2"}
		]
	}`)

	for _, stream := range []bool{false, true} {
		mode := "execute"
		if stream {
			mode = "stream"
		}
		t.Run(mode, func(t *testing.T) {
			cfg := &config.Config{
				Claude: config.ClaudeConfig{
					Cloak: config.ClaudeCloakDefaults{
						CallerSystemAsReminder: true,
					},
				},
			}
			exec := NewClaudeExecutor(cfg)
			auth := newClaudeOAuthAuthForIssue8962("claude-oauth-8962-"+mode, nil, nil)

			body1 := runClaudeIssue8962MessagesRequest(t, exec, auth, sdktranslator.FormatOpenAI, model, turn1OpenAI, stream)
			body2 := runClaudeIssue8962MessagesRequest(t, exec, auth, sdktranslator.FormatOpenAI, model, turn2OpenAI, stream)

			// Top-level system must remain minimal (billing + identity only) so OAuth does not leak caller prompts.
			sys1 := ojson.GetBytes(body1, "system").Array()
			if len(sys1) != 2 {
				t.Fatalf("turn 1 system len = %d, want 2 (billing + identity): %s", len(sys1), string(body1))
			}

			msgs1 := ojson.GetBytes(body1, "messages").Array()
			if len(msgs1) != 1 {
				t.Fatalf("turn 1 messages len = %d, want 1 (no trailing role=system turn): %s", len(msgs1), string(body1))
			}
			if msgs1[0].Get("role").String() != "user" {
				t.Fatalf("turn 1 messages.0.role = %q, want user: %s", msgs1[0].Get("role").String(), string(body1))
			}
			for i, msg := range ojson.GetBytes(body2, "messages").Array() {
				if msg.Get("role").String() == "system" {
					t.Fatalf("turn 2 messages.%d unexpectedly has role=system: %s", i, string(body2))
				}
			}

			contentBlocks := msgs1[0].Get("content").Array()
			if len(contentBlocks) != 3 {
				t.Fatalf("turn 1 messages.0.content len = %d, want 3 (date, caller reminder, user text): %s", len(contentBlocks), msgs1[0].Raw)
			}
			if !strings.Contains(contentBlocks[0].Get("text").String(), "# currentDate") {
				t.Fatalf("content.0 = %q, want currentDate reminder", contentBlocks[0].Get("text").String())
			}
			wantReminder := "<system-reminder>\n" + callerPrompt + "\n</system-reminder>"
			if got := contentBlocks[1].Get("text").String(); got != wantReminder {
				t.Fatalf("content.1 = %q, want %q", got, wantReminder)
			}
			if contentBlocks[2].Get("text").String() != "question 1" || contentBlocks[2].Get("cache_control.ttl").String() != "1h" {
				t.Fatalf("content.2 = %s, want question 1 with 1h cache_control", contentBlocks[2].Raw)
			}

			// Turn 1 and turn 2 prefixes up to messages.0 must be byte-identical.
			if got1, got2 := ojson.GetBytes(body1, "messages.0").Raw, ojson.GetBytes(body2, "messages.0").Raw; got1 != got2 {
				t.Fatalf("messages.0 diverged between turn 1 and turn 2:\nturn1: %s\nturn2: %s", got1, got2)
			}
			if got1, got2 := ojson.GetBytes(body1, "system.1").Raw, ojson.GetBytes(body2, "system.1").Raw; got1 != got2 {
				t.Fatalf("system.1 diverged between turn 1 and turn 2:\nturn1: %s\nturn2: %s", got1, got2)
			}
			if got1, got2 := ojson.GetBytes(body1, "tools").Raw, ojson.GetBytes(body2, "tools").Raw; got1 != got2 {
				t.Fatalf("tools diverged between turn 1 and turn 2:\nturn1: %s\nturn2: %s", got1, got2)
			}
			if got := ojson.GetBytes(body2, "messages.2.content.0.cache_control.ttl").String(); got != "1h" {
				t.Fatalf("turn 2 latest user message cache_control.ttl = %q, want 1h: %s", got, string(body2))
			}
		})
	}

	t.Run("count_tokens", func(t *testing.T) {
		cfg := &config.Config{
			Claude: config.ClaudeConfig{
				Cloak: config.ClaudeCloakDefaults{
					CallerSystemAsReminder: true,
				},
			},
		}
		exec := NewClaudeExecutor(cfg)
		auth := newClaudeOAuthAuthForIssue8962("claude-oauth-8962-count", nil, nil)
		body := runClaudeIssue8962CountTokensRequest(t, exec, auth, sdktranslator.FormatOpenAI, model, turn1OpenAI)
		if ojson.GetBytes(body, "system").Exists() {
			t.Fatalf("count_tokens must not carry top-level system: %s", string(body))
		}
		msgs := ojson.GetBytes(body, "messages").Array()
		if len(msgs) != 1 || msgs[0].Get("role").String() != "user" {
			t.Fatalf("count_tokens messages = %s, want single user turn without trailing role=system", ojson.GetBytes(body, "messages").Raw)
		}
		wantReminder := "<system-reminder>\n" + callerPrompt + "\n</system-reminder>"
		if got := msgs[0].Get("content.0.text").String(); got != wantReminder {
			t.Fatalf("count_tokens messages.0.content.0.text = %q, want %q", got, wantReminder)
		}
		if got := msgs[0].Get("content.1.text").String(); got != "question 1" {
			t.Fatalf("count_tokens messages.0.content.1.text = %q, want question 1", got)
		}
	})
}

func TestClaudeExecutor_CallerSystemAsReminder_AdvisorStrictAndAPIKeyGuards_Issue8962(t *testing.T) {
	const model = "claude-opus-5-5"
	const callerPrompt = "Custom domain rules."

	t.Run("declared_advisor_tool_keeps_top_level_system", func(t *testing.T) {
		cfg := &config.Config{
			Claude: config.ClaudeConfig{
				Cloak: config.ClaudeCloakDefaults{
					CallerSystemAsReminder: true,
				},
			},
		}
		exec := NewClaudeExecutor(cfg)
		auth := newClaudeOAuthAuthForIssue8962("claude-oauth-8962-advisor", nil, nil)

		turn1 := []byte(`{
			"model": "claude-opus-5-5",
			"system": [{"type":"text","text":"` + callerPrompt + `"}],
			"tools": [{"type":"advisor_20260301","name":"advisor","model":"claude-opus-5"}],
			"messages": [{"role":"user","content":"advise me"}]
		}`)
		turn2 := []byte(`{
			"model": "claude-opus-5-5",
			"system": [{"type":"text","text":"` + callerPrompt + `"}],
			"tools": [{"type":"advisor_20260301","name":"advisor","model":"claude-opus-5"}],
			"messages": [
				{"role":"user","content":"advise me"},
				{"role":"assistant","content":[{"type":"server_tool_use","id":"srvtoolu_1","name":"advisor","input":{}},{"type":"advisor_tool_result","tool_use_id":"srvtoolu_1","content":{"type":"advisor_result","text":"tip"}},{"type":"text","text":"done"}]},
				{"role":"user","content":"follow up"}
			]
		}`)

		for _, stream := range []bool{false, true} {
			body1 := runClaudeIssue8962MessagesRequest(t, exec, auth, sdktranslator.FormatClaude, model, turn1, stream)
			body2 := runClaudeIssue8962MessagesRequest(t, exec, auth, sdktranslator.FormatClaude, model, turn2, stream)

			for label, body := range map[string][]byte{"turn1": body1, "turn2": body2} {
				foundTopLevel := false
				for _, blk := range ojson.GetBytes(body, "system").Array() {
					if blk.Get("text").String() == callerPrompt {
						foundTopLevel = true
					}
				}
				if !foundTopLevel {
					t.Fatalf("stream=%v %s: advisor request must keep caller system top-level: %s", stream, label, string(body))
				}
				for _, blk := range ojson.GetBytes(body, "messages.0.content").Array() {
					if strings.Contains(blk.Get("text").String(), callerPrompt) {
						t.Fatalf("stream=%v %s: advisor request must not place caller prompt in messages.0 reminder: %s", stream, label, string(body))
					}
				}
			}
		}

		countBody := runClaudeIssue8962CountTokensRequest(t, exec, auth, sdktranslator.FormatClaude, model, turn1)
		if got := ojson.GetBytes(countBody, "system.0.text").String(); got != callerPrompt {
			t.Fatalf("count_tokens with declared advisor tool system.0.text = %q, want %q: %s", got, callerPrompt, string(countBody))
		}
	})

	t.Run("strict_mode_still_drops_caller_system", func(t *testing.T) {
		cfg := &config.Config{
			Claude: config.ClaudeConfig{
				Cloak: config.ClaudeCloakDefaults{
					CallerSystemAsReminder: true,
				},
			},
		}
		exec := NewClaudeExecutor(cfg)
		auth := newClaudeOAuthAuthForIssue8962(
			"claude-oauth-8962-strict",
			map[string]string{"cloak_strict_mode": "true"},
			nil,
		)
		payload := []byte(`{"model":"claude-opus-5-5","system":"` + callerPrompt + `","messages":[{"role":"user","content":"hello"}]}`)

		for _, stream := range []bool{false, true} {
			body := runClaudeIssue8962MessagesRequest(t, exec, auth, sdktranslator.FormatClaude, model, payload, stream)
			if strings.Contains(string(body), callerPrompt) {
				t.Fatalf("stream=%v strict-mode must drop caller system even with caller-system-as-reminder: %s", stream, string(body))
			}
		}
		countBody := runClaudeIssue8962CountTokensRequest(t, exec, auth, sdktranslator.FormatClaude, model, payload)
		if strings.Contains(string(countBody), callerPrompt) {
			t.Fatalf("count_tokens strict-mode must drop caller system: %s", string(countBody))
		}
	})

	t.Run("uncloaked_api_key_remains_uncloaked_when_global_enabled", func(t *testing.T) {
		cfg := &config.Config{
			Claude: config.ClaudeConfig{
				Cloak: config.ClaudeCloakDefaults{
					CallerSystemAsReminder: true,
				},
			},
			ClaudeKey: []config.ClaudeKey{{
				APIKey:  "sk-ant-api03-uncloaked-8962",
				BaseURL: "https://api.anthropic.com",
			}},
		}
		exec := NewClaudeExecutor(cfg)
		auth := &cliproxyauth.Auth{
			ID:       "claude-apikey-uncloaked-8962",
			Provider: "claude",
			Attributes: map[string]string{
				"api_key":  "sk-ant-api03-uncloaked-8962",
				"base_url": "https://api.anthropic.com",
			},
		}
		payload := []byte(`{"model":"claude-opus-5-5","system":"` + callerPrompt + `","messages":[{"role":"user","content":"hello"}]}`)
		body := runClaudeIssue8962MessagesRequest(t, exec, auth, sdktranslator.FormatClaude, model, payload, false)
		sysBlocks := ojson.GetBytes(body, "system").Array()
		if len(sysBlocks) != 1 || sysBlocks[0].Get("text").String() != callerPrompt {
			t.Fatalf("uncloaked API key system = %s, want single top-level caller block %q: %s", ojson.GetBytes(body, "system").Raw, callerPrompt, string(body))
		}
		if strings.Contains(ojson.GetBytes(body, "messages.0").Raw, "<system-reminder>") {
			t.Fatalf("uncloaked API key must not receive reminder cloaking: %s", string(body))
		}
	})

	t.Run("leading_tool_result_stays_before_reminders", func(t *testing.T) {
		cfg := &config.Config{
			Claude: config.ClaudeConfig{
				Cloak: config.ClaudeCloakDefaults{
					CallerSystemAsReminder: true,
				},
			},
		}
		exec := NewClaudeExecutor(cfg)
		auth := newClaudeOAuthAuthForIssue8962("claude-oauth-8962-toolresult", nil, nil)
		payload := []byte(`{
			"model": "claude-opus-5-5",
			"system": [{"type":"text","text":"` + callerPrompt + `"}],
			"messages": [{
				"role": "user",
				"content": [
					{"type":"tool_result","tool_use_id":"toolu_1","content":"ok"},
					{"type":"text","text":"continue"}
				]
			}]
		}`)
		body := runClaudeIssue8962MessagesRequest(t, exec, auth, sdktranslator.FormatClaude, model, payload, true)
		blocks := ojson.GetBytes(body, "messages.0.content").Array()
		if len(blocks) != 4 {
			t.Fatalf("messages.0.content len = %d, want 4: %s", len(blocks), string(body))
		}
		if blocks[0].Get("type").String() != "tool_result" {
			t.Fatalf("content.0.type = %q, want tool_result", blocks[0].Get("type").String())
		}
		if !strings.Contains(blocks[1].Get("text").String(), "# currentDate") {
			t.Fatalf("content.1 = %q, want currentDate reminder after tool_result", blocks[1].Get("text").String())
		}
		if blocks[2].Get("text").String() != "<system-reminder>\n"+callerPrompt+"\n</system-reminder>" {
			t.Fatalf("content.2 = %q, want caller reminder after currentDate", blocks[2].Get("text").String())
		}
		if blocks[3].Get("text").String() != "continue" {
			t.Fatalf("content.3 = %q, want user text", blocks[3].Get("text").String())
		}
	})
}

func TestClaudeExecutor_CallerSystemAsReminder_Precedence_Issue8962(t *testing.T) {
	t.Run("default_off_uses_mid_conversation_system_turn", func(t *testing.T) {
		policy, settings := resolveClaudeWirePolicy(&config.Config{}, newClaudeOAuthAuthForIssue8962("a", nil, nil), "sk-ant-oat01-x", false)
		if !policy.Cloak || settings.callerSystemAsReminder {
			t.Fatalf("got cloak=%v callerSystemAsReminder=%v, want true/false", policy.Cloak, settings.callerSystemAsReminder)
		}
	})

	t.Run("global_enabled_overridden_by_auth_attr_false", func(t *testing.T) {
		cfg := &config.Config{
			Claude: config.ClaudeConfig{
				Cloak: config.ClaudeCloakDefaults{CallerSystemAsReminder: true},
			},
		}
		auth := newClaudeOAuthAuthForIssue8962("a", map[string]string{"cloak_caller_system_as_reminder": "false"}, nil)
		_, settings := resolveClaudeWirePolicy(cfg, auth, "sk-ant-oat01-x", false)
		if settings.callerSystemAsReminder {
			t.Fatalf("auth attr false must override global true")
		}
	})

	t.Run("metadata_bool_and_home_cloak_precedence", func(t *testing.T) {
		cfgHome := &config.Config{
			Home: config.HomeConfig{Enabled: true},
			Claude: config.ClaudeConfig{
				Cloak: config.ClaudeCloakDefaults{CallerSystemAsReminder: false},
			},
		}
		authMetaTrueHomeFalse := newClaudeOAuthAuthForIssue8962(
			"home-override",
			nil,
			map[string]any{
				"cloak_caller_system_as_reminder": true,
				"credential_options": map[string]any{
					"cloak": map[string]any{
						"caller-system-as-reminder": false,
					},
				},
			},
		)
		_, settingsHome := resolveClaudeWirePolicy(cfgHome, authMetaTrueHomeFalse, "sk-ant-oat01-x", false)
		if settingsHome.callerSystemAsReminder {
			t.Fatalf("Home credential_options.cloak false must override auth metadata true")
		}

		// When Home mode is disabled, credential_options is ignored and auth metadata bool applies.
		cfgLocal := &config.Config{}
		_, settingsLocal := resolveClaudeWirePolicy(cfgLocal, authMetaTrueHomeFalse, "sk-ant-oat01-x", false)
		if !settingsLocal.callerSystemAsReminder {
			t.Fatalf("auth metadata bool true must apply when Home mode is disabled")
		}
	})

	t.Run("per_key_pointer_false_overrides_global_true_and_false_attr_does_not_enable_cloak", func(t *testing.T) {
		cfg := &config.Config{
			Claude: config.ClaudeConfig{
				Cloak: config.ClaudeCloakDefaults{CallerSystemAsReminder: true},
			},
			ClaudeKey: []config.ClaudeKey{{
				APIKey:  "sk-ant-api03-key-override",
				BaseURL: "https://api.anthropic.com",
				Cloak: &config.CloakConfig{
					Mode:                   "always",
					CallerSystemAsReminder: boolPtr8962(false),
				},
			}},
		}
		authKey := &cliproxyauth.Auth{
			ID:       "key-override",
			Provider: "claude",
			Attributes: map[string]string{
				"api_key":  "sk-ant-api03-key-override",
				"base_url": "https://api.anthropic.com",
			},
		}
		policy, settings := resolveClaudeWirePolicy(cfg, authKey, "sk-ant-api03-key-override", false)
		if !policy.Cloak || settings.callerSystemAsReminder {
			t.Fatalf("per-key false override: cloak=%v callerSystemAsReminder=%v, want true/false", policy.Cloak, settings.callerSystemAsReminder)
		}

		// Explicit false attribute on an unprofiled API key must not implicitly enable cloaking.
		authPlain := &cliproxyauth.Auth{
			ID:       "plain-key",
			Provider: "claude",
			Attributes: map[string]string{
				"api_key":                         "sk-ant-api03-plain",
				"base_url":                        "https://api.anthropic.com",
				"cloak_caller_system_as_reminder": "false",
			},
		}
		plainPolicy, _ := resolveClaudeWirePolicy(&config.Config{}, authPlain, "sk-ant-api03-plain", false)
		if plainPolicy.Cloak {
			t.Fatalf("cloak_caller_system_as_reminder=false must not enable cloaking on an unprofiled API key")
		}
	})
}

func TestClaudeExecutor_CallerSystemAsReminder_PayloadBoundary_Issue8962(t *testing.T) {
	const model = "claude-sonnet-5-5"
	const callerPrompt = "Original caller system prompt."
	payload := []byte(`{"model":"claude-sonnet-5-5","system":"` + callerPrompt + `","messages":[{"role":"user","content":"hello"}]}`)

	for _, stream := range []bool{false, true} {
		mode := "execute"
		if stream {
			mode = "stream"
		}
		t.Run("messages/"+mode, func(t *testing.T) {
			cfg := &config.Config{
				Claude: config.ClaudeConfig{
					Cloak: config.ClaudeCloakDefaults{
						CallerSystemAsReminder: true,
					},
				},
				Payload: config.PayloadConfig{
					Override: []config.PayloadRule{{
						Models: []config.PayloadModelRule{{Name: "claude-*", Protocol: "claude"}},
						Params: map[string]any{
							"messages.0.content.1.text": "overridden-reminder-by-payload-rule",
						},
					}},
					Filter: []config.PayloadFilterRule{{
						Models: []config.PayloadModelRule{{Name: "claude-*", Protocol: "claude"}},
						Params: []string{"messages.0.content.0"},
					}},
				},
			}
			exec := NewClaudeExecutor(cfg)
			auth := newClaudeOAuthAuthForIssue8962("claude-oauth-8962-boundary-"+mode, nil, nil)
			body := runClaudeIssue8962MessagesRequest(t, exec, auth, sdktranslator.FormatClaude, model, payload, stream)

			// Filter removed content.0 (currentDate reminder), shifting overridden content.1 into index 0.
			blocks := ojson.GetBytes(body, "messages.0.content").Array()
			if len(blocks) != 2 {
				t.Fatalf("messages.0.content len = %d, want 2 after payload filter: %s", len(blocks), string(body))
			}
			if got := blocks[0].Get("text").String(); got != "overridden-reminder-by-payload-rule" {
				t.Fatalf("messages.0.content.0.text = %q, want payload override preserved: %s", got, string(body))
			}
			if strings.Contains(string(body), "# currentDate") {
				t.Fatalf("filtered currentDate reminder was restored after payload barrier: %s", string(body))
			}
		})
	}

	t.Run("count_tokens", func(t *testing.T) {
		cfg := &config.Config{
			Claude: config.ClaudeConfig{
				Cloak: config.ClaudeCloakDefaults{
					CallerSystemAsReminder: true,
				},
			},
			Payload: config.PayloadConfig{
				Override: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{Name: "claude-*", Protocol: "claude"}},
					Params: map[string]any{
						"messages.0.content.0.text": "count-tokens-overridden-reminder",
					},
				}},
			},
		}
		exec := NewClaudeExecutor(cfg)
		auth := newClaudeOAuthAuthForIssue8962("claude-oauth-8962-boundary-count", nil, nil)
		body := runClaudeIssue8962CountTokensRequest(t, exec, auth, sdktranslator.FormatClaude, model, payload)

		if got := ojson.GetBytes(body, "messages.0.content.0.text").String(); got != "count-tokens-overridden-reminder" {
			t.Fatalf("count_tokens messages.0.content.0.text = %q, want payload override preserved: %s", got, string(body))
		}
	})
}

func TestClaudeExecutor_CallerSystemAsReminder_PreservesCacheControlWithoutTTLAndDatePrefixedPrompt_Issue8962(t *testing.T) {
	const model = "claude-sonnet-5-5"

	t.Run("preserves_caller_cache_control_without_ttl_across_all_entrypoints", func(t *testing.T) {
		const callerPrompt = "Custom domain rules with global cache breakpoint."
		for _, contentCase := range []struct {
			name    string
			payload []byte
		}{
			{
				name:    "string_user_content",
				payload: []byte(`{"model":"` + model + `","max_tokens":128,"system":[{"type":"text","text":"` + callerPrompt + `","cache_control":{"type":"ephemeral","scope":"global"}}],"messages":[{"role":"user","content":"Hello"}]}`),
			},
			{
				name:    "array_user_content",
				payload: []byte(`{"model":"` + model + `","max_tokens":128,"system":[{"type":"text","text":"` + callerPrompt + `","cache_control":{"type":"ephemeral","scope":"global"}}],"messages":[{"role":"user","content":[{"type":"text","text":"Hello"}]}]}`),
			},
		} {
			t.Run(contentCase.name, func(t *testing.T) {
				cfg := &config.Config{
					Claude: config.ClaudeConfig{
						Cloak: config.ClaudeCloakDefaults{
							CallerSystemAsReminder: true,
						},
					},
				}
				exec := NewClaudeExecutor(cfg)

				for _, tc := range []struct {
					name   string
					stream bool
				}{
					{name: "execute", stream: false},
					{name: "stream", stream: true},
				} {
					t.Run(tc.name, func(t *testing.T) {
						auth := newClaudeOAuthAuthForIssue8962("claude-oauth-8962-cc-"+contentCase.name+"-"+tc.name, nil, nil)
						body := runClaudeIssue8962MessagesRequest(t, exec, auth, sdktranslator.FormatClaude, model, contentCase.payload, tc.stream)
						content := ojson.GetBytes(body, "messages.0.content").Array()
						if len(content) != 3 {
							t.Fatalf("%s messages.0.content len = %d, want 3: %s", tc.name, len(content), string(body))
						}
						reminder := content[1]
						if got := reminder.Get("text").String(); got != claudeCallerSystemReminder(callerPrompt) {
							t.Fatalf("%s reminder text = %q, want %q", tc.name, got, claudeCallerSystemReminder(callerPrompt))
						}
						if got := reminder.Get("cache_control.type").String(); got != "ephemeral" {
							t.Fatalf("%s reminder cache_control.type = %q, want ephemeral: %s", tc.name, got, reminder.Raw)
						}
						// The cloak's unscoped identity breakpoint precedes the reminder, so a
						// global scope here would be rejected by Anthropic with a 400.
						if got := reminder.Get("cache_control.scope").String(); got != "" {
							t.Fatalf("%s reminder cache_control.scope = %q, want none after the cloak breakpoint: %s", tc.name, got, reminder.Raw)
						}
					})
				}

				t.Run("count_tokens", func(t *testing.T) {
					auth := newClaudeOAuthAuthForIssue8962("claude-oauth-8962-cc-"+contentCase.name+"-count", nil, nil)
					countBody := runClaudeIssue8962CountTokensRequest(t, exec, auth, sdktranslator.FormatClaude, model, contentCase.payload)
					content := ojson.GetBytes(countBody, "messages.0.content").Array()
					if len(content) != 2 {
						t.Fatalf("count_tokens messages.0.content len = %d, want 2: %s", len(content), string(countBody))
					}
					reminder := content[0]
					if got := reminder.Get("text").String(); got != claudeCallerSystemReminder(callerPrompt) {
						t.Fatalf("count_tokens reminder text = %q, want %q", got, claudeCallerSystemReminder(callerPrompt))
					}
					if got := reminder.Get("cache_control.type").String(); got != "ephemeral" {
						t.Fatalf("count_tokens reminder cache_control.type = %q, want ephemeral: %s", got, reminder.Raw)
					}
					if got := reminder.Get("cache_control.scope").String(); got != "global" {
						t.Fatalf("count_tokens reminder cache_control.scope = %q, want global: %s", got, reminder.Raw)
					}
				})
			})
		}
	})

	t.Run("preserves_date_prefixed_caller_system_prompt_across_all_entrypoints", func(t *testing.T) {
		const callerPrompt = "As you answer the user's questions, you can use the following context:\n# currentDate\nToday's date is 2025-01-01.\n\nAlways answer in French."
		payload := []byte(`{"model":"` + model + `","max_tokens":128,"system":` + marshalJSONStringWithoutHTMLEscape(callerPrompt) + `,"messages":[{"role":"user","content":"Hello"}]}`)
		cfg := &config.Config{
			Claude: config.ClaudeConfig{
				Cloak: config.ClaudeCloakDefaults{
					CallerSystemAsReminder: true,
				},
			},
		}
		exec := NewClaudeExecutor(cfg)

		for _, tc := range []struct {
			name   string
			stream bool
		}{
			{name: "execute", stream: false},
			{name: "stream", stream: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				auth := newClaudeOAuthAuthForIssue8962("claude-oauth-8962-date-"+tc.name, nil, nil)
				body := runClaudeIssue8962MessagesRequest(t, exec, auth, sdktranslator.FormatClaude, model, payload, tc.stream)
				content := ojson.GetBytes(body, "messages.0.content").Array()
				if len(content) != 3 {
					t.Fatalf("%s messages.0.content len = %d, want 3 (currentDate + caller reminder + user text): %s", tc.name, len(content), string(body))
				}
				if !isClaudeCodeCurrentDateReminder(content[0].Get("text").String()) {
					t.Fatalf("%s content[0] is not currentDate reminder: %s", tc.name, content[0].Raw)
				}
				if got := content[1].Get("text").String(); got != claudeCallerSystemReminder(callerPrompt) {
					t.Fatalf("%s content[1] lost caller system prompt: got %q, want %q", tc.name, got, claudeCallerSystemReminder(callerPrompt))
				}
				if got := content[2].Get("text").String(); got != "Hello" {
					t.Fatalf("%s content[2] = %q, want Hello", tc.name, got)
				}
			})
		}

		t.Run("count_tokens", func(t *testing.T) {
			auth := newClaudeOAuthAuthForIssue8962("claude-oauth-8962-date-count", nil, nil)
			countBody := runClaudeIssue8962CountTokensRequest(t, exec, auth, sdktranslator.FormatClaude, model, payload)
			content := ojson.GetBytes(countBody, "messages.0.content").Array()
			if len(content) != 2 {
				t.Fatalf("count_tokens messages.0.content len = %d, want 2: %s", len(content), string(countBody))
			}
			if got := content[0].Get("text").String(); got != claudeCallerSystemReminder(callerPrompt) {
				t.Fatalf("count_tokens content[0] lost caller system prompt: got %q, want %q", got, claudeCallerSystemReminder(callerPrompt))
			}
			if got := content[1].Get("text").String(); got != "Hello" {
				t.Fatalf("count_tokens content[1] = %q, want Hello", got)
			}
		})
	})

	t.Run("dedup_merges_caller_cache_control_or_preserves_separate_block_on_conflict", func(t *testing.T) {
		const callerPrompt = "Shared reminder system text."
		existingReminderJSON := marshalJSONStringWithoutHTMLEscape(claudeCallerSystemReminder(callerPrompt))
		cfg := &config.Config{
			Claude: config.ClaudeConfig{
				Cloak: config.ClaudeCloakDefaults{
					CallerSystemAsReminder: true,
				},
			},
		}
		exec := NewClaudeExecutor(cfg)

		// Subcase 1: existing reminder has no cache_control -> upgraded in place with scope: global.
		uncachedPayload := []byte(`{"model":"` + model + `","max_tokens":128,"system":[{"type":"text","text":"` + callerPrompt + `","cache_control":{"type":"ephemeral","scope":"global"}}],"messages":[{"role":"user","content":[{"type":"text","text":` + existingReminderJSON + `},{"type":"text","text":"Hello"}]}]}`)
		for _, tc := range []struct {
			name   string
			stream bool
		}{
			{name: "execute", stream: false},
			{name: "stream", stream: true},
		} {
			t.Run("merge_uncached/"+tc.name, func(t *testing.T) {
				auth := newClaudeOAuthAuthForIssue8962("claude-oauth-8962-dedup-merge-"+tc.name, nil, nil)
				body := runClaudeIssue8962MessagesRequest(t, exec, auth, sdktranslator.FormatClaude, model, uncachedPayload, tc.stream)
				content := ojson.GetBytes(body, "messages.0.content").Array()
				if len(content) != 3 {
					t.Fatalf("messages.0.content len = %d, want 3 (deduplicated): %s", len(content), string(body))
				}
				if got := content[1].Get("cache_control.scope").String(); got != "" {
					t.Fatalf("merged reminder cache_control.scope = %q, want none after the cloak breakpoint: %s", got, content[1].Raw)
				}
			})
		}
		t.Run("merge_uncached/count_tokens", func(t *testing.T) {
			auth := newClaudeOAuthAuthForIssue8962("claude-oauth-8962-dedup-merge-count", nil, nil)
			countBody := runClaudeIssue8962CountTokensRequest(t, exec, auth, sdktranslator.FormatClaude, model, uncachedPayload)
			content := ojson.GetBytes(countBody, "messages.0.content").Array()
			if len(content) != 2 {
				t.Fatalf("count_tokens messages.0.content len = %d, want 2 (deduplicated): %s", len(content), string(countBody))
			}
			if got := content[0].Get("cache_control.scope").String(); got != "global" {
				t.Fatalf("count_tokens merged reminder cache_control.scope = %q, want global: %s", got, content[0].Raw)
			}
		})

		// Subcase 2: existing reminder has conflicting cache_control -> separate block keeps scope: global.
		conflictPayload := []byte(`{"model":"` + model + `","max_tokens":128,"system":[{"type":"text","text":"` + callerPrompt + `","cache_control":{"type":"ephemeral","scope":"global"}}],"messages":[{"role":"user","content":[{"type":"text","text":` + existingReminderJSON + `,"cache_control":{"type":"ephemeral","ttl":"5m"}},{"type":"text","text":"Hello"}]}]}`)
		for _, tc := range []struct {
			name   string
			stream bool
		}{
			{name: "execute", stream: false},
			{name: "stream", stream: true},
		} {
			t.Run("conflict_separate/"+tc.name, func(t *testing.T) {
				auth := newClaudeOAuthAuthForIssue8962("claude-oauth-8962-dedup-conflict-"+tc.name, nil, nil)
				body := runClaudeIssue8962MessagesRequest(t, exec, auth, sdktranslator.FormatClaude, model, conflictPayload, tc.stream)
				content := ojson.GetBytes(body, "messages.0.content").Array()
				if len(content) != 4 {
					t.Fatalf("messages.0.content len = %d, want 4 (separate reminder on conflict): %s", len(content), string(body))
				}
				if got := content[1].Get("cache_control.scope").String(); got != "" {
					t.Fatalf("inserted reminder cache_control.scope = %q, want none after the cloak breakpoint: %s", got, content[1].Raw)
				}
				if got := content[2].Get("cache_control.ttl").String(); got != "5m" {
					t.Fatalf("existing reminder cache_control.ttl = %q, want 5m preserved: %s", got, content[2].Raw)
				}
			})
		}
		t.Run("conflict_separate/count_tokens", func(t *testing.T) {
			auth := newClaudeOAuthAuthForIssue8962("claude-oauth-8962-dedup-conflict-count", nil, nil)
			countBody := runClaudeIssue8962CountTokensRequest(t, exec, auth, sdktranslator.FormatClaude, model, conflictPayload)
			content := ojson.GetBytes(countBody, "messages.0.content").Array()
			if len(content) != 3 {
				t.Fatalf("count_tokens messages.0.content len = %d, want 3 (separate reminder on conflict): %s", len(content), string(countBody))
			}
			if got := content[0].Get("cache_control.scope").String(); got != "global" {
				t.Fatalf("count_tokens inserted reminder cache_control.scope = %q, want global: %s", got, content[0].Raw)
			}
			if got := content[1].Get("cache_control.ttl").String(); got != "5m" {
				t.Fatalf("count_tokens existing reminder cache_control.ttl = %q, want 5m preserved: %s", got, content[1].Raw)
			}
		})
	})

	t.Run("legacy_model_strips_stale_currentDate_from_string_user_content", func(t *testing.T) {
		const legacyModel = "claude-opus-4-6"
		const callerPrompt = "Legacy caller instructions."
		staleDate := claudeCodeCurrentDateReminder("2025-01-01")
		zeroDays := 0
		cfg := &config.Config{
			Claude: config.ClaudeConfig{
				SessionDatePinDays: &zeroDays,
				Cloak: config.ClaudeCloakDefaults{
					CallerSystemAsReminder: false,
				},
			},
		}
		exec := NewClaudeExecutor(cfg)

		for _, tc := range []struct {
			name         string
			userContent  string
			wantUserText string
			wantLen      int
		}{
			{
				name:        "stale_date_only",
				userContent: staleDate,
				wantLen:     2, // fresh currentDate + caller system reminder
			},
			{
				name:         "stale_date_plus_user_body",
				userContent:  staleDate + "Actual user question",
				wantUserText: "Actual user question",
				wantLen:      3, // fresh currentDate + caller system reminder + user body
			},
		} {
			payload := []byte(`{"model":"` + legacyModel + `","max_tokens":128,"system":"` + callerPrompt + `","messages":[{"role":"user","content":` + marshalJSONStringWithoutHTMLEscape(tc.userContent) + `}]}`)
			for _, stream := range []bool{false, true} {
				mode := "execute"
				if stream {
					mode = "stream"
				}
				t.Run(tc.name+"/"+mode, func(t *testing.T) {
					auth := newClaudeOAuthAuthForIssue8962("claude-oauth-8962-stale-date-"+tc.name+"-"+mode, nil, nil)
					body := runClaudeIssue8962MessagesRequest(t, exec, auth, sdktranslator.FormatClaude, legacyModel, payload, stream)
					content := ojson.GetBytes(body, "messages.0.content").Array()
					if len(content) != tc.wantLen {
						t.Fatalf("messages.0.content len = %d, want %d: %s", len(content), tc.wantLen, string(body))
					}
					dateCount := 0
					for _, blk := range content {
						if isClaudeCodeCurrentDateReminder(blk.Get("text").String()) {
							dateCount++
						}
					}
					if dateCount != 1 {
						t.Fatalf("currentDate reminder count = %d, want 1: %s", dateCount, string(body))
					}
					if strings.Contains(string(body), "2025-01-01") {
						t.Fatalf("stale date 2025-01-01 was not stripped: %s", string(body))
					}
					if got := content[1].Get("text").String(); got != claudeCallerSystemReminder(callerPrompt) {
						t.Fatalf("content[1] = %q, want caller reminder %q", got, claudeCallerSystemReminder(callerPrompt))
					}
					if tc.wantUserText != "" {
						if got := content[2].Get("text").String(); got != tc.wantUserText {
							t.Fatalf("content[2] = %q, want %q", got, tc.wantUserText)
						}
					}
				})
			}
		}
	})

	t.Run("explicit_mode_dedup_does_not_invert_1h_after_5m_ttl_order", func(t *testing.T) {
		const callerPrompt = "Shared reminder system text with 1h cache."
		existingReminderJSON := marshalJSONStringWithoutHTMLEscape(claudeCallerSystemReminder(callerPrompt))
		payload := []byte(`{"model":"` + model + `","max_tokens":128,"prompt_cache_options":{"mode":"explicit"},"system":[{"type":"text","text":"` + callerPrompt + `","cache_control":{"type":"ephemeral","ttl":"1h"}}],"messages":[{"role":"user","content":[{"type":"text","text":"Earlier 5m block","cache_control":{"type":"ephemeral","ttl":"5m"}},{"type":"text","text":` + existingReminderJSON + `},{"type":"text","text":"Hello"}]}]}`)
		cfg := &config.Config{
			Claude: config.ClaudeConfig{
				Cloak: config.ClaudeCloakDefaults{
					CallerSystemAsReminder: true,
				},
			},
		}
		exec := NewClaudeExecutor(cfg)

		assert1hBefore5m := func(t *testing.T, body []byte, label string) {
			t.Helper()
			content := ojson.GetBytes(body, "messages.0.content").Array()
			idx1h, idx5m := -1, -1
			for i, blk := range content {
				ttl := blk.Get("cache_control.ttl").String()
				if ttl == "1h" && idx1h < 0 {
					idx1h = i
				}
				if ttl == "5m" && idx5m < 0 {
					idx5m = i
				}
			}
			if idx1h < 0 || idx5m < 0 || idx1h >= idx5m {
				t.Fatalf("%s expected 1h breakpoint strictly before 5m breakpoint (idx1h=%d, idx5m=%d): %s", label, idx1h, idx5m, string(body))
			}
		}

		for _, tc := range []struct {
			name   string
			stream bool
		}{
			{name: "execute", stream: false},
			{name: "stream", stream: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				auth := newClaudeOAuthAuthForIssue8962("claude-oauth-8962-ttl-order-"+tc.name, nil, nil)
				body := runClaudeIssue8962MessagesRequest(t, exec, auth, sdktranslator.FormatClaude, model, payload, tc.stream)
				assert1hBefore5m(t, body, tc.name)
			})
		}
		t.Run("count_tokens", func(t *testing.T) {
			auth := newClaudeOAuthAuthForIssue8962("claude-oauth-8962-ttl-order-count", nil, nil)
			countBody := runClaudeIssue8962CountTokensRequest(t, exec, auth, sdktranslator.FormatClaude, model, payload)
			assert1hBefore5m(t, countBody, "count_tokens")
		})
	})

	t.Run("explicit_mode_multi_block_system_preserves_A_1h_before_B_5m_when_A_already_exists", func(t *testing.T) {
		const promptA = "System block A with 1h cache."
		const promptB = "System block B with 5m cache."
		existingReminderAJSON := marshalJSONStringWithoutHTMLEscape(claudeCallerSystemReminder(promptA))
		payload := []byte(`{"model":"` + model + `","max_tokens":128,"prompt_cache_options":{"mode":"explicit"},"system":[{"type":"text","text":"` + promptA + `","cache_control":{"type":"ephemeral","ttl":"1h"}},{"type":"text","text":"` + promptB + `","cache_control":{"type":"ephemeral","ttl":"5m"}}],"messages":[{"role":"user","content":[{"type":"text","text":` + existingReminderAJSON + `},{"type":"text","text":"Hello"}]}]}`)
		cfg := &config.Config{
			Claude: config.ClaudeConfig{
				Cloak: config.ClaudeCloakDefaults{
					CallerSystemAsReminder: true,
				},
			},
		}
		exec := NewClaudeExecutor(cfg)

		assertABOrder := func(t *testing.T, body []byte, label string) {
			t.Helper()
			content := ojson.GetBytes(body, "messages.0.content").Array()
			idxA1h, idxB5m := -1, -1
			seen5m := false
			for i, blk := range content {
				text := blk.Get("text").String()
				ttl := blk.Get("cache_control.ttl").String()
				if ttl == "1h" {
					if seen5m {
						t.Fatalf("%s inverted TTL order (1h after 5m) at index %d: %s", label, i, string(body))
					}
					if text == claudeCallerSystemReminder(promptA) && idxA1h < 0 {
						idxA1h = i
					}
				} else if ttl == "5m" {
					seen5m = true
					if text == claudeCallerSystemReminder(promptB) && idxB5m < 0 {
						idxB5m = i
					}
				}
			}
			if idxA1h < 0 || idxB5m < 0 || idxA1h >= idxB5m {
				t.Fatalf("%s expected A(1h) strictly before B(5m) (idxA1h=%d, idxB5m=%d): %s", label, idxA1h, idxB5m, string(body))
			}
		}

		for _, tc := range []struct {
			name   string
			stream bool
		}{
			{name: "execute", stream: false},
			{name: "stream", stream: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				auth := newClaudeOAuthAuthForIssue8962("claude-oauth-8962-multi-ttl-"+tc.name, nil, nil)
				body := runClaudeIssue8962MessagesRequest(t, exec, auth, sdktranslator.FormatClaude, model, payload, tc.stream)
				assertABOrder(t, body, tc.name)
			})
		}
		t.Run("count_tokens", func(t *testing.T) {
			auth := newClaudeOAuthAuthForIssue8962("claude-oauth-8962-multi-ttl-count", nil, nil)
			countBody := runClaudeIssue8962CountTokensRequest(t, exec, auth, sdktranslator.FormatClaude, model, payload)
			assertABOrder(t, countBody, "count_tokens")
		})
	})

	t.Run("unclosed_currentDate_string_preserves_user_question_across_all_entrypoints", func(t *testing.T) {
		const callerPrompt = "Caller instructions."
		const userQuestion = "What is 2+2?"
		unclosedUserContent := claudeCodeCurrentDateReminderPrefix + "2025-01-01.\n" + userQuestion
		payload := []byte(`{"model":"` + model + `","max_tokens":128,"system":"` + callerPrompt + `","messages":[{"role":"user","content":` + marshalJSONStringWithoutHTMLEscape(unclosedUserContent) + `}]}`)
		cfg := &config.Config{
			Claude: config.ClaudeConfig{
				Cloak: config.ClaudeCloakDefaults{
					CallerSystemAsReminder: true,
				},
			},
		}
		exec := NewClaudeExecutor(cfg)

		for _, tc := range []struct {
			name   string
			stream bool
		}{
			{name: "execute", stream: false},
			{name: "stream", stream: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				auth := newClaudeOAuthAuthForIssue8962("claude-oauth-8962-unclosed-date-"+tc.name, nil, nil)
				body := runClaudeIssue8962MessagesRequest(t, exec, auth, sdktranslator.FormatClaude, model, payload, tc.stream)
				if !strings.Contains(ojson.GetBytes(body, "messages.0.content").Raw, userQuestion) {
					t.Fatalf("%s dropped user question after unclosed currentDate prefix: %s", tc.name, string(body))
				}
			})
		}
		t.Run("count_tokens", func(t *testing.T) {
			auth := newClaudeOAuthAuthForIssue8962("claude-oauth-8962-unclosed-date-count", nil, nil)
			countBody := runClaudeIssue8962CountTokensRequest(t, exec, auth, sdktranslator.FormatClaude, model, payload)
			if !strings.Contains(ojson.GetBytes(countBody, "messages.0.content").Raw, userQuestion) {
				t.Fatalf("count_tokens dropped user question after unclosed currentDate prefix: %s", string(countBody))
			}
		})
	})
}
