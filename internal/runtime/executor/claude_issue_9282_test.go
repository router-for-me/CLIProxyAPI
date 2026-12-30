package executor

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	claudeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func makeIssue9282OAuthAuth(id, token, accountUUID, deviceID string) *cliproxyauth.Auth {
	return &cliproxyauth.Auth{
		ID: id,
		Attributes: map[string]string{
			"api_key":  token,
			"base_url": "https://api.anthropic.com",
		},
		Metadata: map[string]any{
			"account_uuid":                        accountUUID,
			claudeauth.ClaudeDeviceIDsMetadataKey: []string{deviceID},
		},
	}
}

func assertIssue9282PromptIDMatchesHeader(t *testing.T, label string, body []byte, headers http.Header) string {
	t.Helper()
	billing := ojson.GetBytes(body, "system.0.text").String()
	billingPromptID := extractClaudeBillingTagValue(billing, "cc_prompt_id")
	if !helps.IsValidClaudePromptID(billingPromptID) {
		t.Fatalf("%s: invalid or missing billing cc_prompt_id=%q (billing=%q)", label, billingPromptID, billing)
	}
	headerPromptID := helps.HeaderValueCaseInsensitive(headers, "X-Claude-Code-Prompt-Id")
	if headerPromptID != billingPromptID {
		t.Fatalf("%s: X-Claude-Code-Prompt-Id=%q, want matching billing cc_prompt_id=%q", label, headerPromptID, billingPromptID)
	}
	return billingPromptID
}

func TestClaudeIssue9282_DerivedPromptIDScopedToCredentialAndSession(t *testing.T) {
	helps.ResetClaudeDiagnosticsForTest()
	t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

	var seenBody []byte
	var seenHeaders http.Header
	wantStream := false
	nextContentJSON := `[{"type":"text","text":"ok"}]`
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		var errRead error
		seenBody, errRead = io.ReadAll(req.Body)
		if errRead != nil {
			return nil, errRead
		}
		seenHeaders = req.Header.Clone()
		if wantStream {
			sse := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_9282_s\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-sonnet-4-6\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n" +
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
		respBody := `{"id":"msg_9282","type":"message","model":"claude-sonnet-4-6","role":"assistant","content":` + nextContentJSON + `,"usage":{"input_tokens":1,"output_tokens":1}}`
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(respBody)),
			Request:    req,
		}, nil
	})

	execCtx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	exec := NewClaudeExecutor(&config.Config{})

	authA := makeIssue9282OAuthAuth(
		"oauth-issue-9282-a",
		"sk-ant-oat-issue-9282-a-1",
		"11111111-1111-4111-8111-111111111111",
		strings.Repeat("a", 64),
	)
	authARefreshed := makeIssue9282OAuthAuth(
		"oauth-issue-9282-a",
		"sk-ant-oat-issue-9282-a-2",
		"11111111-1111-4111-8111-111111111111",
		strings.Repeat("a", 64),
	)
	authB := makeIssue9282OAuthAuth(
		"oauth-issue-9282-b",
		"sk-ant-oat-issue-9282-b-1",
		"22222222-2222-4222-8222-222222222222",
		strings.Repeat("b", 64),
	)

	turn1 := []byte(`{"model":"claude-sonnet-4-6","max_tokens":64,"messages":[{"role":"user","content":"hello"}]}`)
	turn2 := []byte(`{"model":"claude-sonnet-4-6","max_tokens":64,"messages":[{"role":"user","content":"hello"},{"role":"assistant","content":"hi"},{"role":"user","content":"follow up"}]}`)

	send := func(label string, stream bool, auth *cliproxyauth.Auth, payload []byte, headers http.Header) string {
		t.Helper()
		seenBody = nil
		seenHeaders = nil
		wantStream = stream
		req := cliproxyexecutor.Request{Model: "claude-sonnet-4-6", Payload: payload}
		opts := cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatClaude,
			OriginalRequest: payload,
			Headers:         headers,
		}
		if stream {
			res, errStream := exec.ExecuteStream(execCtx, auth, req, opts)
			if errStream != nil {
				t.Fatalf("%s ExecuteStream() error = %v", label, errStream)
			}
			for chunk := range res.Chunks {
				if chunk.Err != nil {
					t.Fatalf("%s ExecuteStream() chunk error = %v", label, chunk.Err)
				}
			}
		} else {
			if _, errExec := exec.Execute(execCtx, auth, req, opts); errExec != nil {
				t.Fatalf("%s Execute() error = %v", label, errExec)
			}
		}
		return assertIssue9282PromptIDMatchesHeader(t, label, seenBody, seenHeaders)
	}

	sess1Headers := http.Header{"X-Session-Affinity": {"33333333-3333-4333-8333-333333333333"}}
	sess2Headers := http.Header{"X-Session-Affinity": {"44444444-4444-4444-8444-444444444444"}}

	pAuthASess1Exec := send("authA/sess1/execute", false, authA, turn1, sess1Headers)
	pAuthASess1Stream := send("authA/sess1/stream", true, authA, turn1, sess1Headers)
	pAuthBSess1Exec := send("authB/sess1/execute", false, authB, turn1, sess1Headers)
	pAuthBSess1Stream := send("authB/sess1/stream", true, authB, turn1, sess1Headers)
	pAuthASess2Exec := send("authA/sess2/execute", false, authA, turn1, sess2Headers)

	if pAuthASess1Exec != pAuthASess1Stream {
		t.Fatalf("execute and stream prompt IDs drifted for same credential/session: exec=%q stream=%q", pAuthASess1Exec, pAuthASess1Stream)
	}
	if pAuthBSess1Exec != pAuthBSess1Stream {
		t.Fatalf("authB execute and stream prompt IDs drifted for same credential/session: exec=%q stream=%q", pAuthBSess1Exec, pAuthBSess1Stream)
	}
	if pAuthASess1Exec == pAuthBSess1Exec {
		t.Fatalf("different credentials produced identical prompt ID %q for same session and message", pAuthASess1Exec)
	}
	if pAuthASess1Exec == pAuthASess2Exec {
		t.Fatalf("different sessions produced identical prompt ID %q for same credential and message", pAuthASess1Exec)
	}

	turn1Tool := []byte(`{"model":"claude-sonnet-4-6","max_tokens":64,"messages":[{"role":"user","content":"hello"},{"role":"assistant","content":[{"type":"tool_use","id":"toolu_9282","name":"Read","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_9282","content":"ok"}]}]}`)

	// Within the same user prompt turn, tool_result continuations and OAuth
	// access-token rotation preserve the active prompt ID, while a new human turn
	// advances to a fresh prompt ID (#9386).
	pAuthASess1Tool := send("authA/sess1/turn1-tool", false, authA, turn1Tool, sess1Headers)
	if pAuthASess1Tool != pAuthASess1Exec {
		t.Fatalf("prompt ID drifted on tool continuation: turn1=%q tool=%q", pAuthASess1Exec, pAuthASess1Tool)
	}
	pAuthARefreshedTool := send("authA-refreshed/sess1/turn1-tool", false, authARefreshed, turn1Tool, sess1Headers)
	if pAuthARefreshedTool != pAuthASess1Exec {
		t.Fatalf("prompt ID drifted after OAuth token refresh on tool continuation: before=%q after=%q", pAuthASess1Exec, pAuthARefreshedTool)
	}
	pAuthASess1Turn2 := send("authA/sess1/turn2", false, authA, turn2, sess1Headers)
	if pAuthASess1Turn2 == pAuthASess1Exec {
		t.Fatalf("prompt ID stayed stuck across new human turn on same credential/session: turn1=%q turn2=%q", pAuthASess1Exec, pAuthASess1Turn2)
	}

	// Without explicit session headers, turn 1 is isolated across credentials,
	// tool continuation reuses turn 1's prompt ID, and turn 2 advances.
	nextContentJSON = `[{"type":"tool_use","id":"toolu_9282","name":"Read","input":{}}]`
	pAuthANoHdrTurn1 := send("authA/no-hdr/turn1", false, authA, turn1, nil)
	nextContentJSON = `[{"type":"text","text":"ok"}]`
	pAuthANoHdrTool := send("authA/no-hdr/turn1-tool", false, authA, turn1Tool, nil)
	pAuthANoHdrTurn2 := send("authA/no-hdr/turn2", false, authA, turn2, nil)
	pAuthBNoHdrTurn1 := send("authB/no-hdr/turn1", false, authB, turn1, nil)
	if pAuthANoHdrTurn1 != pAuthANoHdrTool {
		t.Fatalf("headerless tool continuation prompt ID drifted: turn1=%q tool=%q", pAuthANoHdrTurn1, pAuthANoHdrTool)
	}
	if pAuthANoHdrTurn1 == pAuthANoHdrTurn2 {
		t.Fatalf("headerless multi-turn human prompt ID stayed stuck: turn1=%q turn2=%q", pAuthANoHdrTurn1, pAuthANoHdrTurn2)
	}
	if pAuthANoHdrTurn1 == pAuthBNoHdrTurn1 {
		t.Fatalf("headerless prompt ID collided across credentials: %q", pAuthANoHdrTurn1)
	}
}

func TestClaudeIssue9282_ConfirmedPassthroughFirstTurnPromptIDScopedToCredentialAndSession(t *testing.T) {
	helps.ResetClaudeDiagnosticsForTest()
	t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

	var seenBody []byte
	var seenHeaders http.Header
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		var errRead error
		seenBody, errRead = io.ReadAll(req.Body)
		if errRead != nil {
			return nil, errRead
		}
		seenHeaders = req.Header.Clone()
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"id":"msg_9282_pt","type":"message","model":"claude-sonnet-4-6","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`)),
			Request:    req,
		}, nil
	})

	execCtx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	exec := NewClaudeExecutor(&config.Config{})

	authA := makeIssue9282OAuthAuth(
		"oauth-issue-9282-pt-a",
		"sk-ant-oat-issue-9282-pt-a",
		"11111111-1111-4111-8111-111111111111",
		strings.Repeat("c", 64),
	)
	authB := makeIssue9282OAuthAuth(
		"oauth-issue-9282-pt-b",
		"sk-ant-oat-issue-9282-pt-b",
		"22222222-2222-4222-8222-222222222222",
		strings.Repeat("d", 64),
	)

	makeNativeHeaders := func(sessionID string) http.Header {
		return http.Header{
			"User-Agent":                  {"claude-cli/2.1.354 (external, cli)"},
			"X-App":                       {"cli"},
			"Anthropic-Beta":              {"claude-code-20250219,oauth-2025-04-20,extended-cache-ttl-2025-04-11"},
			"X-Claude-Code-Session-Id":    {sessionID},
			"X-Stainless-Package-Version": {"0.129.0"},
			"X-Stainless-Runtime-Version": {"v26.12.2"},
			"X-Stainless-Os":              {"MacOS"},
			"X-Stainless-Arch":            {"arm64"},
		}
	}

	makeNativePayload := func(sessionID, billingHeader string) []byte {
		doc := ojson.NewDoc([]byte(`{"model":"claude-sonnet-4-6","max_tokens":64,"system":[{"type":"text","text":""},{"type":"text","text":"You are Claude Code, Anthropic's official CLI for Claude.","cache_control":{"type":"ephemeral","ttl":"1h"}}],"messages":[{"role":"user","content":"hello"}],"metadata":{"user_id":""}}`))
		if errSet := doc.Set("system.0.text", billingHeader); errSet != nil {
			t.Fatal(errSet)
		}
		userID := `{"device_id":"` + strings.Repeat("e", 64) + `","account_uuid":"11111111-1111-4111-8111-111111111111","session_id":"` + sessionID + `"}`
		if errSet := doc.Set("metadata.user_id", userID); errSet != nil {
			t.Fatal(errSet)
		}
		return doc.Bytes()
	}

	sendNative := func(label string, auth *cliproxyauth.Auth, sessionID, billingHeader string) string {
		t.Helper()
		seenBody = nil
		seenHeaders = nil
		payload := makeNativePayload(sessionID, billingHeader)
		if _, errExec := exec.Execute(execCtx, auth, cliproxyexecutor.Request{
			Model:   "claude-sonnet-4-6",
			Payload: payload,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatClaude,
			OriginalRequest: payload,
			Headers:         makeNativeHeaders(sessionID),
		}); errExec != nil {
			t.Fatalf("%s Execute() error = %v", label, errExec)
		}
		return assertIssue9282PromptIDMatchesHeader(t, label, seenBody, seenHeaders)
	}

	billingNoPromptID := "x-anthropic-billing-header: cc_version=2.1.354." + computeFingerprint("hello", "2.1.354") + "; cc_entrypoint=cli;"
	const nativeSess1 = "55555555-5555-4555-8555-555555555555"
	const nativeSess2 = "66666666-6666-4666-8666-666666666666"

	pAuthASess1 := sendNative("native/authA/sess1", authA, nativeSess1, billingNoPromptID)
	pAuthBSess1 := sendNative("native/authB/sess1", authB, nativeSess1, billingNoPromptID)
	pAuthASess2 := sendNative("native/authA/sess2", authA, nativeSess2, billingNoPromptID)

	if pAuthASess1 == pAuthBSess1 {
		t.Fatalf("confirmed native passthrough first turn collided across credentials: %q", pAuthASess1)
	}
	if pAuthASess1 == pAuthASess2 {
		t.Fatalf("confirmed native passthrough first turn collided across sessions: %q", pAuthASess1)
	}

	const explicitPromptID = "77777777-7777-4777-8777-777777777777"
	billingExplicit := billingNoPromptID + " cc_prompt_id=" + explicitPromptID + ";"
	gotExplicit := sendNative("native/authA/explicit", authA, "88888888-8888-4888-8888-888888888888", billingExplicit)
	if gotExplicit != explicitPromptID {
		t.Fatalf("explicit cc_prompt_id = %q, want %q", gotExplicit, explicitPromptID)
	}
}

func TestClaudeIssue9282_ResolveContinuityTagsParityAndCredentialFallbacks(t *testing.T) {
	helps.ResetClaudeDiagnosticsForTest()
	t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

	payload := []byte(`{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hello"}]}`)
	headers := http.Header{"X-Session-Affinity": {"99999999-9999-4999-8999-999999999999"}}

	authAccountA := &cliproxyauth.Auth{
		Attributes: map[string]string{"api_key": "sk-ant-oat-account-a"},
		Metadata:   map[string]any{"account_uuid": "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"},
	}
	authAccountB := &cliproxyauth.Auth{
		Attributes: map[string]string{"api_key": "sk-ant-oat-account-b"},
		Metadata:   map[string]any{"account_uuid": "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"},
	}

	_, pBytesA, _, okBytesA := resolveClaudeContinuityTags(context.Background(), nil, authAccountA, headers, payload, false, "", "")
	_, pDocA, _, okDocA := resolveClaudeContinuityTagsDoc(context.Background(), nil, authAccountA, headers, ojson.NewDoc(payload), false, "", "")
	_, pBytesB, _, okBytesB := resolveClaudeContinuityTags(context.Background(), nil, authAccountB, headers, payload, false, "", "")
	_, pDocB, _, okDocB := resolveClaudeContinuityTagsDoc(context.Background(), nil, authAccountB, headers, ojson.NewDoc(payload), false, "", "")
	if !okBytesA || !okDocA || !okBytesB || !okDocB {
		t.Fatalf("expected continuity resolution to succeed: ok=(%v,%v,%v,%v)", okBytesA, okDocA, okBytesB, okDocB)
	}
	if pBytesA != pDocA {
		t.Fatalf("bytes/doc parity mismatch for authAccountA: bytes=%q doc=%q", pBytesA, pDocA)
	}
	if pBytesB != pDocB {
		t.Fatalf("bytes/doc parity mismatch for authAccountB: bytes=%q doc=%q", pBytesB, pDocB)
	}
	if pBytesA == pBytesB {
		t.Fatalf("account-only credentials produced identical prompt ID %q", pBytesA)
	}

	// Lazily populating claude_device_ids after turn 1 must not shift the
	// deterministic prompt ID when account_uuid is already present.
	authAccountA.Metadata[claudeauth.ClaudeDeviceIDsMetadataKey] = []string{strings.Repeat("f", 64)}
	_, pDocAAfterDevicePool, _, okAfter := resolveClaudeContinuityTagsDoc(context.Background(), nil, authAccountA, headers, ojson.NewDoc(payload), false, "", "")
	if !okAfter {
		t.Fatal("expected continuity resolution after device pool initialization to succeed")
	}
	if pDocAAfterDevicePool != pDocA {
		t.Fatalf("prompt ID drifted after lazy device pool init: before=%q after=%q", pDocA, pDocAAfterDevicePool)
	}

	// Bare API-key credentials (no ID/Index/Metadata) sharing a confirmed native
	// session must still derive distinct prompt IDs across credentials.
	nativeHeaders := http.Header{"X-Claude-Code-Session-Id": {"12121212-1212-4121-8121-121212121212"}}
	bareKeyA := &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "sk-ant-api-bare-a"}}
	bareKeyB := &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "sk-ant-api-bare-b"}}
	_, pKeyA, _, okKeyA := resolveClaudeContinuityTagsDoc(context.Background(), nil, bareKeyA, nativeHeaders, ojson.NewDoc(payload), true, "", "")
	_, pKeyB, _, okKeyB := resolveClaudeContinuityTagsDoc(context.Background(), nil, bareKeyB, nativeHeaders, ojson.NewDoc(payload), true, "", "")
	if !okKeyA || !okKeyB {
		t.Fatalf("expected bare-key continuity resolution to succeed: ok=(%v,%v)", okKeyA, okKeyB)
	}
	if pKeyA == pKeyB {
		t.Fatalf("bare API-key credentials sharing confirmed native session produced identical prompt ID %q", pKeyA)
	}
}
