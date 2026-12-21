package executor

import (
	"context"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func chatMidSessionPayload(model string) []byte {
	return []byte(`{"model":"` + model + `","messages":[` +
		`{"role":"system","content":"Top rule"},` +
		`{"role":"user","content":"hi"},` +
		`{"role":"assistant","content":"ok"},` +
		`{"role":"developer","content":"Mid rule"},` +
		`{"role":"user","content":"go"}]}`)
}

type chatPlacementCall func(t *testing.T, ex *ClaudeExecutor, ctx context.Context, auth *cliproxyauth.Auth, model string, payload []byte) error

var chatPlacementCalls = map[string]chatPlacementCall{
	"execute": func(t *testing.T, ex *ClaudeExecutor, ctx context.Context, auth *cliproxyauth.Auth, model string, payload []byte) error {
		t.Helper()
		_, err := ex.Execute(ctx, auth, cliproxyexecutor.Request{Model: model, Payload: payload},
			cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI})
		return err
	},
	"stream": func(t *testing.T, ex *ClaudeExecutor, ctx context.Context, auth *cliproxyauth.Auth, model string, payload []byte) error {
		t.Helper()
		result, err := ex.ExecuteStream(ctx, auth, cliproxyexecutor.Request{Model: model, Payload: payload},
			cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI})
		if err != nil {
			return err
		}
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				return chunk.Err
			}
		}
		return nil
	},
	"count_tokens": func(t *testing.T, ex *ClaudeExecutor, ctx context.Context, auth *cliproxyauth.Auth, model string, payload []byte) error {
		t.Helper()
		_, err := ex.CountTokens(ctx, auth, cliproxyexecutor.Request{Model: model, Payload: payload},
			cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI})
		return err
	},
}

func TestChatCompletionsMidSessionSystemStaysInPlace(t *testing.T) {
	const model = "claude-opus-5-5"
	for name, call := range chatPlacementCalls {
		t.Run(name, func(t *testing.T) {
			upstream := &midSystemUpstream{}
			ex := NewClaudeExecutor(midSystemConfig())
			if err := call(t, ex, upstream.context(t, nil), midSystemAuth(), model, chatMidSessionPayload(model)); err != nil {
				t.Fatalf("call error = %v", err)
			}
			if !upstream.called {
				t.Fatal("expected the request to reach the upstream")
			}
			messages := ojson.GetBytes(upstream.body, "messages").Array()
			last := len(messages) - 1
			if last < 1 || messages[last].Get("role").String() != "system" || messages[last-1].Get("role").String() != "user" {
				t.Fatalf("want the mid-session system turn right after the last user message; body=%s", upstream.body)
			}
			if got := claudeMessageContentText(messages[last].Get("content")); got != "Mid rule" {
				t.Fatalf("in-place system turn = %q, want %q; body=%s", got, "Mid rule", upstream.body)
			}
		})
	}
}

func TestChatCompletionsMidSessionSystemKeepsTopLevelPathForLegacyModel(t *testing.T) {
	const model = "claude-sonnet-4-5"
	upstream := &midSystemUpstream{}
	ex := NewClaudeExecutor(midSystemConfig())
	if err := chatPlacementCalls["execute"](t, ex, upstream.context(t, nil), midSystemAuth(), model, chatMidSessionPayload(model)); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if texts := claudeSystemTurnTexts(upstream.body); len(texts) != 0 {
		t.Fatalf("legacy body carries system turns %q; body=%s", texts, upstream.body)
	}
	body := string(upstream.body)
	top, mid := strings.Index(body, "Top rule"), strings.Index(body, "Mid rule")
	if top < 0 || mid < 0 || mid < top {
		t.Fatalf("want both instructions in source order; body=%s", upstream.body)
	}
}

func TestChatCompletionsMidSessionSystemDroppedByStrictCloaking(t *testing.T) {
	const model = "claude-opus-5-5"
	for name, call := range chatPlacementCalls {
		t.Run(name, func(t *testing.T) {
			upstream := &midSystemUpstream{}
			ex := NewClaudeExecutor(midSystemConfig())
			auth := responsesPlacementAuth(map[string]string{"cloak_strict_mode": "true"})
			if err := call(t, ex, upstream.context(t, nil), auth, model, chatMidSessionPayload(model)); err != nil {
				t.Fatalf("call error = %v", err)
			}
			if !upstream.called {
				t.Fatal("expected the request to reach the upstream")
			}
			body := string(upstream.body)
			if strings.Contains(body, "Top rule") || strings.Contains(body, "Mid rule") {
				t.Fatalf("strict cloaking must drop every caller instruction; body=%s", upstream.body)
			}
		})
	}
}

func TestChatCompletionsMidSessionSystemUncloakedStaysTopLevel(t *testing.T) {
	const model = "claude-opus-5-5"
	upstream := &midSystemUpstream{}
	ex := NewClaudeExecutor(midSystemConfig())
	auth := responsesPlacementAuth(map[string]string{"cloak_mode": "never"})
	if err := chatPlacementCalls["execute"](t, ex, upstream.context(t, nil), auth, model, chatMidSessionPayload(model)); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if texts := claudeSystemTurnTexts(upstream.body); len(texts) != 0 {
		t.Fatalf("uncloaked body carries system turns %q; body=%s", texts, upstream.body)
	}
	if got := ojson.GetBytes(upstream.body, "system.#.text").Raw; got != `["Top rule","Mid rule"]` {
		t.Fatalf("system = %s, want both instructions in source order; body=%s", got, upstream.body)
	}
}

func TestChatCompletionsMidSessionSystemRebuildOptInKeepsTopLevel(t *testing.T) {
	const model = "claude-opus-5-5"
	upstream := &midSystemUpstream{}
	ex := NewClaudeExecutor(midSystemConfig())
	auth := responsesPlacementAuth(map[string]string{"rebuild_mid_system_message": "true"})
	if err := chatPlacementCalls["execute"](t, ex, upstream.context(t, nil), auth, model, chatMidSessionPayload(model)); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	messages := ojson.GetBytes(upstream.body, "messages").Array()
	if len(messages) == 0 || messages[len(messages)-1].Get("role").String() == "system" {
		t.Fatalf("rebuild_mid_system_message must not keep mid-session turn after the final user message; body=%s", upstream.body)
	}
	if got := claudeSystemTurnTexts(upstream.body); len(got) != 2 || got[0] != "Top rule" || got[1] != "Mid rule" {
		t.Fatalf("cloaked leading system turns = %q, want [Top rule, Mid rule] in source order; body=%s", got, upstream.body)
	}
}

func midSystemOAuthAuth() *cliproxyauth.Auth {
	return &cliproxyauth.Auth{
		ID:       "claude-oauth-chat-mid-system",
		Provider: "claude",
		Metadata: map[string]any{
			"type":         "claude",
			"access_token": "sk-ant-oat01-chat-mid-system-token",
			"account_uuid": "11111111-2222-4333-8444-555555555555",
			"device_id":    "0000000000000000000000000000000000000000000000000000000000000000",
		},
	}
}

func TestChatCompletionsMidSessionSystemPreservesAppendOnlyPrefixUnderCloak(t *testing.T) {
	const model = "claude-opus-5-5"
	turn1 := []byte(`{"model":"claude-opus-5-5","messages":[
		{"role":"system","content":"base"},
		{"role":"user","content":"q1"},
		{"role":"system","content":"budget 100"}
	]}`)
	turn2 := []byte(`{"model":"claude-opus-5-5","messages":[
		{"role":"system","content":"base"},
		{"role":"user","content":"q1"},
		{"role":"system","content":"budget 100"},
		{"role":"assistant","content":"a1"},
		{"role":"user","content":"q2"},
		{"role":"system","content":"budget 90"}
	]}`)

	for _, tc := range []struct {
		name                   string
		auth                   func() *cliproxyauth.Auth
		callerSystemAsReminder bool
	}{
		{name: "api-key default cloak", auth: midSystemAuth, callerSystemAsReminder: false},
		{name: "api-key caller-system-as-reminder", auth: midSystemAuth, callerSystemAsReminder: true},
		{name: "oauth default cloak", auth: midSystemOAuthAuth, callerSystemAsReminder: false},
		{name: "oauth caller-system-as-reminder", auth: midSystemOAuthAuth, callerSystemAsReminder: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := midSystemConfig()
			cfg.Claude.Cloak.CallerSystemAsReminder = tc.callerSystemAsReminder
			ex := NewClaudeExecutor(cfg)

			up1 := &midSystemUpstream{}
			if err := chatPlacementCalls["execute"](t, ex, up1.context(t, nil), tc.auth(), model, turn1); err != nil {
				t.Fatalf("turn1 error = %v", err)
			}
			up2 := &midSystemUpstream{}
			if err := chatPlacementCalls["execute"](t, ex, up2.context(t, nil), tc.auth(), model, turn2); err != nil {
				t.Fatalf("turn2 error = %v", err)
			}

			m1 := ojson.GetBytes(up1.body, "messages").Array()
			m2 := ojson.GetBytes(up2.body, "messages").Array()
			if len(m2) <= len(m1) {
				t.Fatalf("turn2 should append messages: len(m1)=%d len(m2)=%d", len(m1), len(m2))
			}
			// Compare roles and text content of the shared prefix (rolling cache_control may move off turn1's last user block).
			for i := range m1 {
				if m1[i].Get("role").String() != m2[i].Get("role").String() {
					t.Fatalf("messages[%d].role changed: %q -> %q", i, m1[i].Get("role").String(), m2[i].Get("role").String())
				}
				if got1, got2 := claudeMessageContentText(m1[i].Get("content")), claudeMessageContentText(m2[i].Get("content")); got1 != got2 {
					t.Fatalf("messages[%d] text changed: %q -> %q", i, got1, got2)
				}
			}
			if got := claudeMessageContentText(m2[len(m2)-1].Get("content")); got != "budget 90" {
				t.Fatalf("turn2 trailing system text = %q, want budget 90; body=%s", got, up2.body)
			}
		})
	}
}

func TestChatCompletionsMidSessionSystemDuplicateTextPreservesExplicitCacheControl(t *testing.T) {
	const model = "claude-opus-5-5"
	payload := []byte(`{
		"model":"claude-opus-5-5",
		"prompt_cache_options":{"mode":"explicit"},
		"messages":[
			{"role":"system","content":"Rule","cache_control":{"type":"ephemeral"}},
			{"role":"user","content":"Question"},
			{"role":"developer","content":"Rule"}
		]
	}`)

	for _, tc := range []struct {
		name string
		auth func() *cliproxyauth.Auth
	}{
		{name: "api-key cloaked", auth: midSystemAuth},
		{name: "oauth", auth: midSystemOAuthAuth},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := &midSystemUpstream{}
			ex := NewClaudeExecutor(midSystemConfig())
			if err := chatPlacementCalls["execute"](t, ex, upstream.context(t, nil), tc.auth(), model, payload); err != nil {
				t.Fatalf("Execute() error = %v", err)
			}
			if !upstream.called {
				t.Fatal("expected the request to reach the upstream")
			}
			foundExplicitCC := false
			ojson.GetBytes(upstream.body, "messages").ForEach(func(_, msg ojson.Result) bool {
				if msg.Get("role").String() != "system" {
					return true
				}
				msg.Get("content").ForEach(func(_, blk ojson.Result) bool {
					if blk.Get("text").String() == "Rule" && blk.Get("cache_control.type").String() == "ephemeral" {
						foundExplicitCC = true
						return false
					}
					return true
				})
				return !foundExplicitCC
			})
			if !foundExplicitCC {
				t.Fatalf("caller explicit cache_control on leading system block was lost; body=%s", upstream.body)
			}
		})
	}
}

func TestChatCompletionsMidSessionSystemLocalCountTokensKeepsTopLevel(t *testing.T) {
	const model = "claude-opus-5-5"
	for _, attributes := range []map[string]string{
		{"base_url": "https://example.invalid"},
		{"base_url": "https://example.invalid", "cloak_strict_mode": "true"},
	} {
		upstream := &midSystemUpstream{}
		ex := NewClaudeExecutor(midSystemConfig())
		auth := responsesPlacementAuth(attributes)
		resp, err := ex.CountTokens(upstream.context(t, nil), auth, cliproxyexecutor.Request{Model: model, Payload: chatMidSessionPayload(model)},
			cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI})
		if err != nil {
			t.Fatalf("CountTokens(%v) error = %v, want a local estimate", attributes, err)
		}
		if upstream.called {
			t.Fatalf("CountTokens(%v) must estimate locally for a custom base URL", attributes)
		}
		if len(resp.Payload) == 0 {
			t.Fatalf("CountTokens(%v) returned an empty payload", attributes)
		}
	}
}

func TestChatCompletionsMidSessionSystemLateLegacyOverrideRejected(t *testing.T) {
	upstream := &midSystemUpstream{}
	cfg := midSystemConfig()
	cfg.Payload.Override = []config.PayloadRule{{
		Models: []config.PayloadModelRule{{Name: "*"}},
		Params: map[string]any{"model": "claude-haiku-4-5-20251001"},
	}}
	ex := NewClaudeExecutor(cfg)
	err := chatPlacementCalls["execute"](t, ex, upstream.context(t, nil), midSystemAuth(), "claude-opus-5-5", chatMidSessionPayload("claude-opus-5-5"))
	assertMidSystemRejected(t, err, upstream)
}
