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
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func newClaudeIssue9429APIKeyAuth(id string) *cliproxyauth.Auth {
	return &cliproxyauth.Auth{
		ID:       id,
		Provider: "claude",
		Attributes: map[string]string{
			"api_key":             "sk-ant-api03-issue9429-key",
			"base_url":            "https://api.anthropic.com",
			"fingerprint_profile": "claude-code-cli",
		},
	}
}

func runClaudeIssue9429Request(
	t *testing.T,
	exec *ClaudeExecutor,
	auth *cliproxyauth.Auth,
	sourceFormat sdktranslator.Format,
	model string,
	payload []byte,
	sessionID string,
	stream bool,
) []byte {
	t.Helper()
	var seenBody []byte
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		seenBody, _ = io.ReadAll(req.Body)
		if stream || ojson.GetBytes(seenBody, "stream").Bool() {
			sse := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_9429\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"" + model + "\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n" +
				"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
				"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"PINEAPPLE\"}}\n\n" +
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
			Body:       io.NopCloser(strings.NewReader(`{"id":"msg_9429","type":"message","model":"` + model + `","role":"assistant","content":[{"type":"text","text":"PINEAPPLE"}],"usage":{"input_tokens":1,"output_tokens":1}}`)),
			Request:    req,
		}, nil
	})
	execCtx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	headers := http.Header{
		"User-Agent":   {"custom-agent/1.0"},
		"X-Session-Id": {sessionID},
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

func extractClaudeBillingCCVersion(t *testing.T, body []byte) string {
	t.Helper()
	billingText := ojson.GetBytes(body, "system.0.text").String()
	const prefix = "cc_version="
	start := strings.Index(billingText, prefix)
	if start < 0 {
		t.Fatalf("missing cc_version in billing header: %q", billingText)
	}
	rest := billingText[start+len(prefix):]
	end := strings.IndexByte(rest, ';')
	if end < 0 {
		return rest
	}
	return rest[:end]
}

func TestInjectClaudeCodeCurrentDatePreservesTrailingUserPromptInSharedTextBlock(t *testing.T) {
	const (
		callerDate   = "2026-10-24"
		injectedDate = "2026-10-25"
		userPrompt   = "Reply with exactly the word PINEAPPLE."
	)
	callerReminder := strings.TrimRight(claudeCodeCurrentDateReminder(callerDate), "\n")

	t.Run("shared_block_preserves_prompt_and_is_idempotent", func(t *testing.T) {
		sharedText := callerReminder + "\n" + userPrompt
		payload := []byte(`{"messages":[{"role":"user","content":[{"type":"text","text":` + marshalJSONStringWithoutHTMLEscape(sharedText) + `,"extra":"keep"}]}]}`)

		first := injectClaudeCodeCurrentDate(payload, injectedDate)
		second := injectClaudeCodeCurrentDate(first, injectedDate)
		if !bytes.Equal(first, second) {
			t.Fatalf("currentDate injection is not idempotent:\nfirst:  %s\nsecond: %s", first, second)
		}

		content := ojson.GetBytes(first, "messages.0.content").Array()
		if len(content) != 2 {
			t.Fatalf("messages.0.content len = %d, want 2: %s", len(content), first)
		}
		if got := content[0].Get("text").String(); got != claudeCodeCurrentDateReminder(injectedDate) {
			t.Fatalf("content[0].text = %q, want canonical currentDate reminder", got)
		}
		if content[0].Get("cache_control").Exists() {
			t.Fatalf("content[0] must not have cache_control: %s", content[0].Raw)
		}
		assertEphemeralUserTextBlock(t, content[1], userPrompt, "")
		if got := content[1].Get("extra").String(); got != "keep" {
			t.Fatalf("content[1].extra = %q, want keep", got)
		}
	})

	t.Run("shared_block_preserves_existing_cache_control_and_explicit_mode", func(t *testing.T) {
		sharedText := callerReminder + "\n" + userPrompt
		payload := []byte(`{"messages":[{"role":"user","content":[{"type":"text","text":` + marshalJSONStringWithoutHTMLEscape(sharedText) + `,"cache_control":{"type":"ephemeral","ttl":"1h"}}]}]}`)

		outDefault := injectClaudeCodeCurrentDateInternal(payload, injectedDate, false)
		contentDefault := ojson.GetBytes(outDefault, "messages.0.content").Array()
		if len(contentDefault) != 2 {
			t.Fatalf("default mode content len = %d, want 2: %s", len(contentDefault), outDefault)
		}
		assertEphemeralUserTextBlock(t, contentDefault[1], userPrompt, "1h")

		noCCPayload := []byte(`{"messages":[{"role":"user","content":[{"type":"text","text":` + marshalJSONStringWithoutHTMLEscape(sharedText) + `}]}]}`)
		outExplicit := injectClaudeCodeCurrentDateInternal(noCCPayload, injectedDate, true)
		contentExplicit := ojson.GetBytes(outExplicit, "messages.0.content").Array()
		if len(contentExplicit) != 2 {
			t.Fatalf("explicit mode content len = %d, want 2: %s", len(contentExplicit), outExplicit)
		}
		if got := contentExplicit[1].Get("text").String(); got != userPrompt {
			t.Fatalf("explicit mode content[1].text = %q, want %q", got, userPrompt)
		}
		if contentExplicit[1].Get("cache_control").Exists() {
			t.Fatalf("explicit mode must not synthesize cache_control: %s", contentExplicit[1].Raw)
		}
	})

	t.Run("multiple_leading_current_date_reminders_stripped", func(t *testing.T) {
		sharedText := claudeCodeCurrentDateReminder("2026-10-20") + claudeCodeCurrentDateReminder(callerDate) + userPrompt
		payload := []byte(`{"messages":[{"role":"user","content":[{"type":"text","text":` + marshalJSONStringWithoutHTMLEscape(sharedText) + `}]}]}`)

		out := injectClaudeCodeCurrentDate(payload, injectedDate)
		content := ojson.GetBytes(out, "messages.0.content").Array()
		if len(content) != 2 {
			t.Fatalf("content len = %d, want 2: %s", len(content), out)
		}
		if got := strings.Count(string(out), "Today's date is"); got != 1 {
			t.Fatalf("date reminder count = %d, want 1: %s", got, out)
		}
		assertEphemeralUserTextBlock(t, content[1], userPrompt, "")
	})

	t.Run("crlf_and_leading_indentation_preserved", func(t *testing.T) {
		indentedPrompt := "  indented prompt with <tags> & \"quotes\""
		sharedText := callerReminder + "\r\n" + indentedPrompt
		payload := []byte(`{"messages":[{"role":"user","content":[{"type":"text","text":` + marshalJSONStringWithoutHTMLEscape(sharedText) + `}]}]}`)

		out := injectClaudeCodeCurrentDate(payload, injectedDate)
		content := ojson.GetBytes(out, "messages.0.content").Array()
		if len(content) != 2 {
			t.Fatalf("content len = %d, want 2: %s", len(content), out)
		}
		assertEphemeralUserTextBlock(t, content[1], indentedPrompt, "")
		if strings.Contains(content[1].Raw, `\u003c`) {
			t.Fatalf("user text angle brackets must not be HTML-escaped: %s", content[1].Raw)
		}
	})

	t.Run("shared_block_with_following_caller_reminder_keeps_cache_on_user_block", func(t *testing.T) {
		callerContextReminder := "<system-reminder>\nCaller instructions\n</system-reminder>"
		sharedText := callerReminder + "\n" + callerContextReminder
		payload := []byte(`{"messages":[{"role":"user","content":[{"type":"text","text":` + marshalJSONStringWithoutHTMLEscape(sharedText) + `},{"type":"text","text":` + marshalJSONStringWithoutHTMLEscape(userPrompt) + `}]}]}`)

		out := injectClaudeCodeCurrentDate(payload, injectedDate)
		content := ojson.GetBytes(out, "messages.0.content").Array()
		if len(content) != 3 {
			t.Fatalf("content len = %d, want 3 (currentDate + caller reminder + user prompt): %s", len(content), out)
		}
		if got := content[1].Get("text").String(); got != callerContextReminder {
			t.Fatalf("content[1].text = %q, want %q", got, callerContextReminder)
		}
		if content[1].Get("cache_control").Exists() {
			t.Fatalf("caller reminder block must not steal default cache_control: %s", content[1].Raw)
		}
		if strings.Contains(content[1].Raw, `\u003c`) {
			t.Fatalf("caller reminder angle brackets must not be HTML-escaped: %s", content[1].Raw)
		}
		assertEphemeralUserTextBlock(t, content[2], userPrompt, "")
	})

	t.Run("pure_current_date_with_trailing_whitespace_skipped", func(t *testing.T) {
		onlyReminder := callerReminder + "   \n\t  "
		payload := []byte(`{"messages":[{"role":"user","content":[{"type":"text","text":` + marshalJSONStringWithoutHTMLEscape(onlyReminder) + `},{"type":"text","text":` + marshalJSONStringWithoutHTMLEscape(userPrompt) + `}]}]}`)

		out := injectClaudeCodeCurrentDate(payload, injectedDate)
		content := ojson.GetBytes(out, "messages.0.content").Array()
		if len(content) != 2 {
			t.Fatalf("content len = %d, want 2: %s", len(content), out)
		}
		assertEphemeralUserTextBlock(t, content[1], userPrompt, "")
	})

	t.Run("unclosed_current_date_prefix_preserves_user_prompt", func(t *testing.T) {
		unclosedText := claudeCodeCurrentDateReminderPrefix + "2026-10-24.\n" + userPrompt
		payload := []byte(`{"messages":[{"role":"user","content":[{"type":"text","text":` + marshalJSONStringWithoutHTMLEscape(unclosedText) + `}]}]}`)

		out := injectClaudeCodeCurrentDate(payload, injectedDate)
		content := ojson.GetBytes(out, "messages.0.content").Array()
		if len(content) != 2 {
			t.Fatalf("content len = %d, want 2: %s", len(content), out)
		}
		assertEphemeralUserTextBlock(t, content[1], unclosedText, "")
	})

	t.Run("tool_result_followed_by_shared_block", func(t *testing.T) {
		sharedText := callerReminder + "\n" + userPrompt
		payload := []byte(`{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Read","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"ok"},{"type":"text","text":` + marshalJSONStringWithoutHTMLEscape(sharedText) + `}]}]}`)

		out := injectClaudeCodeCurrentDate(payload, injectedDate)
		content := ojson.GetBytes(out, "messages.1.content").Array()
		if len(content) != 3 {
			t.Fatalf("messages.1.content len = %d, want 3: %s", len(content), out)
		}
		if got := content[0].Get("type").String(); got != "tool_result" {
			t.Fatalf("content[0].type = %q, want tool_result", got)
		}
		if got := content[1].Get("text").String(); got != claudeCodeCurrentDateReminder(injectedDate) {
			t.Fatalf("content[1].text = %q, want canonical currentDate reminder", got)
		}
		assertEphemeralUserTextBlock(t, content[2], userPrompt, "")
	})

	t.Run("prompt_before_reminder_kept_verbatim", func(t *testing.T) {
		promptFirst := userPrompt + "\n" + callerReminder
		payload := []byte(`{"messages":[{"role":"user","content":[{"type":"text","text":` + marshalJSONStringWithoutHTMLEscape(promptFirst) + `}]}]}`)

		out := injectClaudeCodeCurrentDate(payload, injectedDate)
		content := ojson.GetBytes(out, "messages.0.content").Array()
		if len(content) != 2 {
			t.Fatalf("content len = %d, want 2: %s", len(content), out)
		}
		assertEphemeralUserTextBlock(t, content[1], promptFirst, "")
	})
}

func TestClaudeBillingFingerprintMessageTextSharedCurrentDateBlock(t *testing.T) {
	const userPrompt = "Reply with exactly the word PINEAPPLE."
	callerReminder := strings.TrimRight(claudeCodeCurrentDateReminder("2026-10-24"), "\n")

	sharedPayload := []byte(`{"messages":[{"role":"user","content":[{"type":"text","text":` + marshalJSONStringWithoutHTMLEscape(callerReminder+"\n"+userPrompt) + `}]}]}`)
	splitPayload := []byte(`{"messages":[{"role":"user","content":[{"type":"text","text":` + marshalJSONStringWithoutHTMLEscape(claudeCodeCurrentDateReminder("2026-10-24")) + `},{"type":"text","text":` + marshalJSONStringWithoutHTMLEscape(userPrompt) + `}]}]}`)

	if got := claudeBillingFingerprintMessageText(sharedPayload); got != userPrompt {
		t.Fatalf("claudeBillingFingerprintMessageText(shared) = %q, want %q", got, userPrompt)
	}
	if got := claudeBillingFingerprintMessageTextDoc(ojson.NewDoc(sharedPayload)); got != userPrompt {
		t.Fatalf("claudeBillingFingerprintMessageTextDoc(shared) = %q, want %q", got, userPrompt)
	}
	if gotShared, gotSplit := claudeBillingFingerprintMessageText(sharedPayload), claudeBillingFingerprintMessageText(splitPayload); gotShared != gotSplit {
		t.Fatalf("shared fingerprint text %q != split fingerprint text %q", gotShared, gotSplit)
	}

	pureReminderPayload := []byte(`{"messages":[{"role":"user","content":[{"type":"text","text":` + marshalJSONStringWithoutHTMLEscape(claudeCodeCurrentDateReminder("2026-10-24")) + `}]}]}`)
	if got := claudeBillingFingerprintMessageText(pureReminderPayload); got != "" {
		t.Fatalf("claudeBillingFingerprintMessageText(pure reminder) = %q, want empty", got)
	}

	chainedReminderPayload := []byte(`{"messages":[{"role":"user","content":[{"type":"text","text":` + marshalJSONStringWithoutHTMLEscape(callerReminder+"\n<system-reminder>\ncaller\n</system-reminder>") + `},{"type":"text","text":` + marshalJSONStringWithoutHTMLEscape(userPrompt) + `}]}]}`)
	if got := claudeBillingFingerprintMessageText(chainedReminderPayload); got != userPrompt {
		t.Fatalf("claudeBillingFingerprintMessageText(chained reminder) = %q, want %q", got, userPrompt)
	}

	unclosedText := claudeCodeCurrentDateReminderPrefix + "2026-10-24.\n" + userPrompt
	unclosedPayload := []byte(`{"messages":[{"role":"user","content":[{"type":"text","text":` + marshalJSONStringWithoutHTMLEscape(unclosedText) + `}]}]}`)
	if got := claudeBillingFingerprintMessageText(unclosedPayload); got != unclosedText {
		t.Fatalf("claudeBillingFingerprintMessageText(unclosed) = %q, want %q", got, unclosedText)
	}
}

func TestClaudeIssue9429CloakedSharedCurrentDateBlockEndToEnd(t *testing.T) {
	helps.ResetClaudeDiagnosticsForTest()
	t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

	const (
		model      = "claude-sonnet-5-5"
		callerDate = "2026-10-24"
		userPrompt = "Reply with exactly the word PINEAPPLE."
	)
	callerReminder := strings.TrimRight(claudeCodeCurrentDateReminder(callerDate), "\n")
	sharedText := callerReminder + "\n" + userPrompt

	t.Run("chat_completions_single_string_reminder_then_prompt", func(t *testing.T) {
		exec := NewClaudeExecutor(&config.Config{})
		chatPayload := []byte(`{"model":"` + model + `","max_tokens":64,"messages":[{"role":"user","content":` + marshalJSONStringWithoutHTMLEscape(sharedText) + `}]}`)
		splitChatPayload := []byte(`{"model":"` + model + `","max_tokens":64,"messages":[{"role":"user","content":[{"type":"text","text":` + marshalJSONStringWithoutHTMLEscape(callerReminder) + `},{"type":"text","text":` + marshalJSONStringWithoutHTMLEscape(userPrompt) + `}]}]}`)

		for _, stream := range []bool{false, true} {
			mode := "execute"
			if stream {
				mode = "stream"
			}
			t.Run(mode, func(t *testing.T) {
				authShared := newClaudeIssue9429APIKeyAuth("claude-apikey-9429-chat-shared-" + mode)
				bodyShared := runClaudeIssue9429Request(t, exec, authShared, sdktranslator.FormatOpenAI, model, chatPayload, "session-9429-chat-shared-"+mode, stream)

				content := ojson.GetBytes(bodyShared, "messages.0.content").Array()
				if len(content) != 2 {
					t.Fatalf("messages.0.content len = %d, want 2 (currentDate + user prompt): %s", len(content), bodyShared)
				}
				if got := content[0].Get("text").String(); got != claudeCodeCurrentDateReminder(callerDate) {
					t.Fatalf("content[0].text = %q, want canonical currentDate reminder for %s", got, callerDate)
				}
				if got := content[1].Get("text").String(); got != userPrompt {
					t.Fatalf("content[1].text = %q, want %q: %s", got, userPrompt, bodyShared)
				}
				if got := strings.Count(string(bodyShared), "Today's date is"); got != 1 {
					t.Fatalf("date reminder count = %d, want 1: %s", got, bodyShared)
				}

				authSplit := newClaudeIssue9429APIKeyAuth("claude-apikey-9429-chat-split-" + mode)
				bodySplit := runClaudeIssue9429Request(t, exec, authSplit, sdktranslator.FormatOpenAI, model, splitChatPayload, "session-9429-chat-split-"+mode, stream)
				if gotShared, gotSplit := extractClaudeBillingCCVersion(t, bodyShared), extractClaudeBillingCCVersion(t, bodySplit); gotShared != gotSplit {
					t.Fatalf("billing cc_version mismatch between shared (%q) and split (%q) blocks", gotShared, gotSplit)
				}
			})
		}
	})

	t.Run("messages_array_single_block_reminder_then_prompt", func(t *testing.T) {
		exec := NewClaudeExecutor(&config.Config{})
		messagesPayload := []byte(`{"model":"` + model + `","max_tokens":64,"messages":[{"role":"user","content":[{"type":"text","text":` + marshalJSONStringWithoutHTMLEscape(sharedText) + `}]}]}`)

		for _, tc := range []struct {
			name   string
			auth   *cliproxyauth.Auth
			stream bool
		}{
			{name: "apikey_profile/execute", auth: newClaudeIssue9429APIKeyAuth("claude-apikey-9429-msg-exec"), stream: false},
			{name: "apikey_profile/stream", auth: newClaudeIssue9429APIKeyAuth("claude-apikey-9429-msg-stream"), stream: true},
			{name: "oauth/execute", auth: newClaudeOAuthAuthForIssue8962("claude-oauth-9429-msg-exec", nil, nil), stream: false},
			{name: "oauth/stream", auth: newClaudeOAuthAuthForIssue8962("claude-oauth-9429-msg-stream", nil, nil), stream: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				body := runClaudeIssue9429Request(t, exec, tc.auth, sdktranslator.FormatClaude, model, messagesPayload, "session-9429-msg-"+tc.name, tc.stream)
				content := ojson.GetBytes(body, "messages.0.content").Array()
				if len(content) != 2 {
					t.Fatalf("messages.0.content len = %d, want 2: %s", len(content), body)
				}
				if got := content[0].Get("text").String(); got != claudeCodeCurrentDateReminder(callerDate) {
					t.Fatalf("content[0].text = %q, want canonical currentDate reminder for %s", got, callerDate)
				}
				if got := content[1].Get("text").String(); got != userPrompt {
					t.Fatalf("content[1].text = %q, want %q: %s", got, userPrompt, body)
				}
			})
		}
	})

	t.Run("caller_system_as_reminder_and_legacy_model_preserve_prompt_order", func(t *testing.T) {
		const callerSystem = "Be concise."
		for _, tc := range []struct {
			name                   string
			model                  string
			callerSystemAsReminder bool
		}{
			{name: "caller_system_as_reminder", model: model, callerSystemAsReminder: true},
			{name: "legacy_model", model: "claude-opus-4-6", callerSystemAsReminder: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cfg := &config.Config{
					Claude: config.ClaudeConfig{
						Cloak: config.ClaudeCloakDefaults{
							CallerSystemAsReminder: tc.callerSystemAsReminder,
						},
					},
				}
				exec := NewClaudeExecutor(cfg)
				auth := newClaudeOAuthAuthForIssue8962("claude-oauth-9429-"+tc.name, nil, nil)
				chatPayload := []byte(`{"model":"` + tc.model + `","max_tokens":64,"messages":[{"role":"system","content":"` + callerSystem + `"},{"role":"user","content":` + marshalJSONStringWithoutHTMLEscape(sharedText) + `}]}`)

				body := runClaudeIssue9429Request(t, exec, auth, sdktranslator.FormatOpenAI, tc.model, chatPayload, "session-9429-"+tc.name, false)
				content := ojson.GetBytes(body, "messages.0.content").Array()
				if len(content) != 3 {
					t.Fatalf("messages.0.content len = %d, want 3 (currentDate + caller system reminder + user prompt): %s", len(content), body)
				}
				if got := content[0].Get("text").String(); got != claudeCodeCurrentDateReminder(callerDate) {
					t.Fatalf("content[0].text = %q, want currentDate reminder", got)
				}
				if got := content[1].Get("text").String(); got != claudeCallerSystemReminder(callerSystem) {
					t.Fatalf("content[1].text = %q, want caller system reminder %q", got, claudeCallerSystemReminder(callerSystem))
				}
				if got := content[2].Get("text").String(); got != userPrompt {
					t.Fatalf("content[2].text = %q, want %q: %s", got, userPrompt, body)
				}
			})
		}
	})

	t.Run("multi_turn_chat_completions_keeps_first_user_prompt_and_prefix_stable", func(t *testing.T) {
		exec := NewClaudeExecutor(&config.Config{})
		auth := newClaudeIssue9429APIKeyAuth("claude-apikey-9429-multiturn")
		sessionID := "session-9429-multiturn"

		turn1Payload := []byte(`{"model":"` + model + `","max_tokens":64,"messages":[{"role":"user","content":` + marshalJSONStringWithoutHTMLEscape(sharedText) + `}]}`)
		turn2Payload := []byte(`{"model":"` + model + `","max_tokens":64,"messages":[{"role":"user","content":` + marshalJSONStringWithoutHTMLEscape(sharedText) + `},{"role":"assistant","content":"PINEAPPLE"},{"role":"user","content":"Say it again."}]}`)

		body1 := runClaudeIssue9429Request(t, exec, auth, sdktranslator.FormatOpenAI, model, turn1Payload, sessionID, false)
		body2 := runClaudeIssue9429Request(t, exec, auth, sdktranslator.FormatOpenAI, model, turn2Payload, sessionID, false)

		msg0Turn1 := ojson.GetBytes(body1, "messages.0").Raw
		msg0Turn2 := ojson.GetBytes(body2, "messages.0").Raw
		if msg0Turn1 != msg0Turn2 {
			t.Fatalf("messages[0] drifted between turn 1 and turn 2:\nturn1: %s\nturn2: %s", msg0Turn1, msg0Turn2)
		}
		if got := ojson.GetBytes(body2, "messages.0.content.1.text").String(); got != userPrompt {
			t.Fatalf("turn 2 messages[0].content[1].text = %q, want %q: %s", got, userPrompt, body2)
		}
		if got1, got2 := extractClaudeBillingCCVersion(t, body1), extractClaudeBillingCCVersion(t, body2); got1 != got2 {
			t.Fatalf("billing cc_version drifted between turn 1 (%q) and turn 2 (%q)", got1, got2)
		}
	})

	t.Run("payload_configuration_remains_final_semantic_barrier", func(t *testing.T) {
		cfg := &config.Config{
			Payload: config.PayloadConfig{
				Override: []config.PayloadRule{
					{
						Models: []config.PayloadModelRule{{Name: model, Protocol: "claude"}},
						Params: map[string]any{
							"messages.0.content.1.text": "OVERRIDDEN_BY_PAYLOAD_RULE",
						},
					},
				},
			},
		}
		exec := NewClaudeExecutor(cfg)
		auth := newClaudeIssue9429APIKeyAuth("claude-apikey-9429-payload-barrier")
		chatPayload := []byte(`{"model":"` + model + `","max_tokens":64,"messages":[{"role":"user","content":` + marshalJSONStringWithoutHTMLEscape(sharedText) + `}]}`)

		body := runClaudeIssue9429Request(t, exec, auth, sdktranslator.FormatOpenAI, model, chatPayload, "session-9429-payload-barrier", false)
		if got := ojson.GetBytes(body, "messages.0.content.1.text").String(); got != "OVERRIDDEN_BY_PAYLOAD_RULE" {
			t.Fatalf("payload override barrier did not take final effect, got %q: %s", got, body)
		}
	})
}
