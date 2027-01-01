package executor

import (
	"bytes"
	"context"
	"fmt"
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

// TestClaudeBillingFingerprintMultiTurnUsesFirstUserText verifies that in a multi-turn conversation,
// the billing fingerprint derives from the first user message (the stable conversation anchor)
// rather than the latest user message. If it derives from the latest user message, every new
// turn produces a new buildHash, altering system[0] and invalidating the entire prompt cache prefix.
func TestClaudeBillingFingerprintMultiTurnUsesFirstUserText(t *testing.T) {
	payload := []byte(`{
		"model": "claude-opus-5",
		"system": "You are a helpful assistant.",
		"messages": [
			{"role": "user", "content": "initial conversation turn"},
			{"role": "assistant", "content": "Understood."},
			{"role": "user", "content": [
				{"type": "text", "text": "<system-reminder>currentDate</system-reminder>"},
				{"type": "text", "text": "second conversation turn"}
			]}
		]
	}`)

	want := "initial conversation turn"
	got := claudeBillingFingerprintMessageText(payload)
	if got != want {
		t.Fatalf("claudeBillingFingerprintMessageText() = %q, want first user text %q (latest user text busts prompt cache prefix across turns)", got, want)
	}
}

// TestClaudeBillingFingerprintEdgeCases checks boundaries: no user message, empty message,
// non-text parts only, reminder only, multiple text blocks.
func TestClaudeBillingFingerprintEdgeCases(t *testing.T) {
	// 1. No messages
	if got := claudeBillingFingerprintMessageText([]byte(`{"messages":[]}`)); got != "" {
		t.Fatalf("empty messages: got %q, want empty", got)
	}

	// 2. Only assistant message
	if got := claudeBillingFingerprintMessageText([]byte(`{"messages":[{"role":"assistant","content":"hi"}]}`)); got != "" {
		t.Fatalf("only assistant message: got %q, want empty", got)
	}

	// 3. User message without text
	if got := claudeBillingFingerprintMessageText([]byte(`{"messages":[{"role":"user","content":[{"type":"image"}]}]}`)); got != "" {
		t.Fatalf("user message with no text: got %q, want empty", got)
	}

	// 4. User message with only system reminder
	if got := claudeBillingFingerprintMessageText([]byte(`{"messages":[{"role":"user","content":[{"type":"text","text":"<system-reminder>date</system-reminder>"}]}]}`)); got != "" {
		t.Fatalf("user message with only reminder: got %q, want empty", got)
	}

	// 5. Multiple text blocks: skips proxy reminders, takes the first real text
	multiPart := []byte(`{"messages":[{"role":"user","content":[
		{"type":"text","text":"<system-reminder>date</system-reminder>"},
		{"type":"text","text":"real user question"},
		{"type":"text","text":"additional context"}
	]}]}`)
	if got := claudeBillingFingerprintMessageText(multiPart); got != "real user question" {
		t.Fatalf("multi-part user message: got %q, want first real text", got)
	}
}

func TestComputeFingerprintUsesNativeUTF16Indices(t *testing.T) {
	for _, tt := range []struct {
		name, text, want string
	}{
		{name: "emoji before sampled positions", text: "😀abcdefghijklmnopqrstuvwxyz", want: "dac"},
		{name: "sampled high surrogate", text: "abc😀abcdefghijklmnop", want: "695"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := computeFingerprint(tt.text, "2.1.280"); got != tt.want {
				t.Errorf("fingerprint = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestClaudeCloakedSingleTurnPrefixStability asserts that repeated identical single-turn requests
// (such as the repro in Issue #5730) produce identical upstream request bodies so that Anthropic
// prompt caching hits rather than misses on every run.
func TestClaudeCloakedSingleTurnPrefixStability(t *testing.T) {
	var capturedBodies [][]byte
	call := 0
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		body, errRead := io.ReadAll(req.Body)
		if errRead != nil {
			t.Fatal(errRead)
		}
		capturedBodies = append(capturedBodies, body)
		call++
		response := fmt.Sprintf(`{"id":"msg_%d","type":"message","model":"claude-opus-5","role":"assistant","content":[{"type":"text","text":"OK"}],"usage":{"input_tokens":10,"output_tokens":2}}`, call)
		header := make(http.Header)
		header.Set("Content-Type", "application/json")
		header.Set("request-id", fmt.Sprintf("req_upstream_%d", call))
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     header,
			Body:       io.NopCloser(strings.NewReader(response)),
			Request:    req,
		}, nil
	})

	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	auth := &cliproxyauth.Auth{
		ID:         "test-cloaked-oauth",
		Attributes: map[string]string{"api_key": "sk-ant-oat-test-oauth-key"},
		Metadata: map[string]any{
			"account_uuid": "11111111-2222-4333-8444-555555555555",
			claudeauth.ClaudeDeviceIDsMetadataKey: []string{
				"0000000000000000000000000000000000000000000000000000000000000001",
			},
		},
	}
	exec := NewClaudeExecutor(&config.Config{})
	options := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatClaude,
	}

	systemPrompt := "You are an expert software engineer with deep knowledge of distributed systems..."
	payload1 := fmt.Sprintf(`{
		"model": "claude-opus-5",
		"system": [{"type": "text", "text": %q, "cache_control": {"type": "ephemeral"}}],
		"messages": [{"role": "user", "content": "Say OK."}],
		"max_tokens": 100
	}`, systemPrompt)

	req1 := cliproxyexecutor.Request{Model: "claude-opus-5", Payload: []byte(payload1)}
	if _, err := exec.Execute(ctx, auth, req1, options); err != nil {
		t.Fatalf("request 1 failed: %v", err)
	}

	// Request 2: identical payload sent shortly after (reproducing Issue #5730)
	req2 := cliproxyexecutor.Request{Model: "claude-opus-5", Payload: []byte(payload1)}
	if _, err := exec.Execute(ctx, auth, req2, options); err != nil {
		t.Fatalf("request 2 failed: %v", err)
	}

	if len(capturedBodies) != 2 {
		t.Fatalf("expected 2 captured bodies, got %d", len(capturedBodies))
	}

	body1 := capturedBodies[0]
	body2 := capturedBodies[1]

	if !bytes.Equal(body1, body2) {
		t.Fatalf("upstream request body changed between identical single-turn requests:\nBody 1: %s\nBody 2: %s", string(body1), string(body2))
	}
}

// TestClaudeCloakedSingleTurnPrefixStabilityWithPinnedSession verifies that even when
// a caller explicitly pins X-Session-ID on repeated identical single-turn requests,
// the upstream request body remains 100% byte-for-byte identical across requests.
func TestClaudeCloakedSingleTurnPrefixStabilityWithPinnedSession(t *testing.T) {
	var capturedBodies [][]byte
	call := 0
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		body, errRead := io.ReadAll(req.Body)
		if errRead != nil {
			t.Fatal(errRead)
		}
		capturedBodies = append(capturedBodies, body)
		call++
		response := fmt.Sprintf(`{"id":"msg_%d","type":"message","model":"claude-opus-5","role":"assistant","content":[{"type":"text","text":"OK"}],"usage":{"input_tokens":10,"output_tokens":2}}`, call)
		header := make(http.Header)
		header.Set("Content-Type", "application/json")
		header.Set("request-id", fmt.Sprintf("req_upstream_%d", call))
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     header,
			Body:       io.NopCloser(strings.NewReader(response)),
			Request:    req,
		}, nil
	})

	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	auth := &cliproxyauth.Auth{
		ID:         "test-cloaked-oauth-pinned",
		Attributes: map[string]string{"api_key": "sk-ant-oat-test-oauth-key-pinned"},
		Metadata: map[string]any{
			"account_uuid": "11111111-2222-4333-8444-555555555555",
			claudeauth.ClaudeDeviceIDsMetadataKey: []string{
				"0000000000000000000000000000000000000000000000000000000000000001",
			},
		},
	}
	exec := NewClaudeExecutor(&config.Config{})
	options := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatClaude,
		Headers:      http.Header{"X-Session-ID": []string{"pinned-session-42"}},
	}

	systemPrompt := "You are an expert software engineer with deep knowledge of distributed systems..."
	payload1 := fmt.Sprintf(`{
		"model": "claude-opus-5",
		"system": [{"type": "text", "text": %q, "cache_control": {"type": "ephemeral"}}],
		"messages": [{"role": "user", "content": "Say OK."}],
		"max_tokens": 100
	}`, systemPrompt)

	req1 := cliproxyexecutor.Request{Model: "claude-opus-5", Payload: []byte(payload1)}
	if _, err := exec.Execute(ctx, auth, req1, options); err != nil {
		t.Fatalf("request 1 failed: %v", err)
	}

	req2 := cliproxyexecutor.Request{Model: "claude-opus-5", Payload: []byte(payload1)}
	if _, err := exec.Execute(ctx, auth, req2, options); err != nil {
		t.Fatalf("request 2 failed: %v", err)
	}

	if len(capturedBodies) != 2 {
		t.Fatalf("expected 2 captured bodies, got %d", len(capturedBodies))
	}

	body1 := capturedBodies[0]
	body2 := capturedBodies[1]

	if !bytes.Equal(body1, body2) {
		t.Fatalf("upstream request body changed between identical requests with pinned session:\nBody 1: %s\nBody 2: %s", string(body1), string(body2))
	}
}

// TestClaudeCloakedMultiTurnPrefixStability verifies that across turns in a multi-turn conversation:
//  1. The prompt-cache prefix fields (cc_version buildHash, system.1 identity, messages[0], and messages[1])
//     remain invariant between Turn 1, Turn 2, and Turn 3.
//  2. Multi-turn cloaked requests chain cc_prev_req, diagnostics.previous_message_id, fresh per-turn
//     cc_prompt_id, 1-based cc_prompt_index/cc_turn_index, and cc_exact_input=true (#9386).
//  3. Repeated requests of the exact same multi-turn history replay prior continuity tags without
//     advancing counters and produce 100% byte-identical upstream bodies.
func TestClaudeCloakedMultiTurnPrefixStability(t *testing.T) {
	helps.ResetClaudeDiagnosticsForTest()
	t.Cleanup(helps.ResetClaudeDiagnosticsForTest)
	var capturedBodies [][]byte
	call := 0
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		body, errRead := io.ReadAll(req.Body)
		if errRead != nil {
			t.Fatal(errRead)
		}
		capturedBodies = append(capturedBodies, body)
		call++
		responseText := "Understood."
		if call == 3 {
			responseText = "Here is the answer to question 2."
		}
		response := fmt.Sprintf(`{"id":"msg_%d","type":"message","model":"claude-opus-5","role":"assistant","content":[{"type":"text","text":%q}],"usage":{"input_tokens":10,"output_tokens":2}}`, call, responseText)
		header := make(http.Header)
		header.Set("Content-Type", "application/json")
		header.Set("request-id", fmt.Sprintf("req_upstream_%d", call))
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     header,
			Body:       io.NopCloser(strings.NewReader(response)),
			Request:    req,
		}, nil
	})

	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	auth := &cliproxyauth.Auth{
		ID:         "test-cloaked-multiturn-oauth",
		Attributes: map[string]string{"api_key": "sk-ant-oat-test-oauth-key-multiturn", "cloak_mode": "always"},
		Metadata: map[string]any{
			"account_uuid": "11111111-2222-4333-8444-555555555555",
			claudeauth.ClaudeDeviceIDsMetadataKey: []string{
				"0000000000000000000000000000000000000000000000000000000000000001",
			},
		},
	}
	exec := NewClaudeExecutor(&config.Config{})
	options := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatClaude,
	}

	systemPrompt := "You are an expert software engineer with deep knowledge of distributed systems..."
	turn1Payload := fmt.Sprintf(`{
		"model": "claude-opus-5",
		"system": [{"type": "text", "text": %q, "cache_control": {"type": "ephemeral"}}],
		"messages": [
			{"role": "user", "content": "turn 0 user prompt"},
			{"role": "assistant", "content": "Earlier response."},
			{"role": "user", "content": "turn 1 user prompt"}
		],
		"max_tokens": 100
	}`, systemPrompt)

	turn2Payload := fmt.Sprintf(`{
		"model": "claude-opus-5",
		"system": [{"type": "text", "text": %q, "cache_control": {"type": "ephemeral"}}],
		"messages": [
			{"role": "user", "content": "turn 0 user prompt"},
			{"role": "assistant", "content": "Earlier response."},
			{"role": "user", "content": "turn 1 user prompt"},
			{"role": "assistant", "content": "Understood."},
			{"role": "user", "content": "turn 2 user prompt with new question"}
		],
		"max_tokens": 100
	}`, systemPrompt)

	if _, err := exec.Execute(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-5", Payload: []byte(turn1Payload)}, options); err != nil {
		t.Fatalf("turn 1 failed: %v", err)
	}
	if _, err := exec.Execute(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-5", Payload: []byte(turn2Payload)}, options); err != nil {
		t.Fatalf("turn 2 failed: %v", err)
	}

	if len(capturedBodies) != 2 {
		t.Fatalf("expected 2 captured bodies, got %d", len(capturedBodies))
	}

	body1 := capturedBodies[0]
	body2 := capturedBodies[1]

	// 1. Verify system[0] billing header version and buildHash match across turns
	sys1 := ojson.GetBytes(body1, "system.0.text").String()
	sys2 := ojson.GetBytes(body2, "system.0.text").String()
	ver1 := extractTag(sys1, "cc_version=")
	ver2 := extractTag(sys2, "cc_version=")
	if ver1 != ver2 {
		t.Fatalf("cc_version buildHash changed across turns: turn1=%q turn2=%q (busts prompt cache prefix)", ver1, ver2)
	}

	// 2. Verify system[1] CLI identity block matches across turns
	agent1 := ojson.GetBytes(body1, "system.1").Raw
	agent2 := ojson.GetBytes(body2, "system.1").Raw
	if agent1 != agent2 {
		t.Fatalf("system.1 identity block differs across turns:\nTurn 1: %s\nTurn 2: %s", agent1, agent2)
	}

	// 3. Verify messages[0] (the first user message anchor) matches across turns
	msg1User := ojson.GetBytes(body1, "messages.0").Raw
	msg2User := ojson.GetBytes(body2, "messages.0").Raw
	if msg1User != msg2User {
		t.Fatalf("messages.0 differs across turns:\nTurn 1: %s\nTurn 2: %s", msg1User, msg2User)
	}

	// 4. Verify messages[1] (the relocated caller system instructions) matches across turns
	msg1Sys := ojson.GetBytes(body1, "messages.1").Raw
	msg2Sys := ojson.GetBytes(body2, "messages.1").Raw
	if msg1Sys != msg2Sys {
		t.Fatalf("messages.1 differs across turns:\nTurn 1: %s\nTurn 2: %s", msg1Sys, msg2Sys)
	}

	// 5. Verify Turn 1/2 continuity progression (fresh cc_prompt_id, cc_prev_req, diagnostics, 1/1 -> 2/2)
	prompt1 := extractTag(sys1, "cc_prompt_id=")
	prompt2 := extractTag(sys2, "cc_prompt_id=")
	if prompt1 == "" || prompt2 == "" || prompt1 == prompt2 {
		t.Fatalf("expected distinct non-empty cc_prompt_id across turns: turn1=%q turn2=%q", prompt1, prompt2)
	}
	if strings.Contains(sys1, "cc_prev_req=") {
		t.Fatalf("turn 1 must omit cc_prev_req: %s", sys1)
	}
	if !strings.Contains(sys2, "cc_prev_req=req_upstream_1;") {
		t.Fatalf("turn 2 missing chained cc_prev_req=req_upstream_1;: %s", sys2)
	}
	if got := ojson.GetBytes(body2, "diagnostics.previous_message_id").String(); got != "msg_1" {
		t.Fatalf("turn 2 diagnostics.previous_message_id = %q, want msg_1", got)
	}

	// 6. Verify repeated turn 2 replays prior continuity tags (2/2, same prompt_id) and is 100% byte-identical
	if _, err := exec.Execute(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-5", Payload: []byte(turn2Payload)}, options); err != nil {
		t.Fatalf("turn 2 repeat failed: %v", err)
	}
	if len(capturedBodies) != 3 {
		t.Fatalf("expected 3 captured bodies, got %d", len(capturedBodies))
	}
	if !bytes.Equal(capturedBodies[1], capturedBodies[2]) {
		t.Fatalf("repeated multi-turn request body differs:\nTurn 2:        %s\nTurn 2 repeat: %s", string(capturedBodies[1]), string(capturedBodies[2]))
	}

	// 7. Verify Turn 3 maintains identical prompt cache prefix while chaining continuity, and repeated Turn 3 is byte-identical
	turn3Payload := fmt.Sprintf(`{
		"model": "claude-opus-5",
		"system": [{"type": "text", "text": %q, "cache_control": {"type": "ephemeral"}}],
		"messages": [
			{"role": "user", "content": "turn 0 user prompt"},
			{"role": "assistant", "content": "Earlier response."},
			{"role": "user", "content": "turn 1 user prompt"},
			{"role": "assistant", "content": "Understood."},
			{"role": "user", "content": "turn 2 user prompt with new question"},
			{"role": "assistant", "content": "Here is the answer to question 2."},
			{"role": "user", "content": "turn 3 user prompt asking for more"}
		],
		"max_tokens": 100
	}`, systemPrompt)

	if _, err := exec.Execute(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-5", Payload: []byte(turn3Payload)}, options); err != nil {
		t.Fatalf("turn 3 failed: %v", err)
	}
	if _, err := exec.Execute(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-5", Payload: []byte(turn3Payload)}, options); err != nil {
		t.Fatalf("turn 3 repeat failed: %v", err)
	}

	if len(capturedBodies) != 5 {
		t.Fatalf("expected 5 captured bodies, got %d", len(capturedBodies))
	}

	body3 := capturedBodies[3]
	body3Repeat := capturedBodies[4]
	sys3 := ojson.GetBytes(body3, "system.0.text").String()
	ver3 := extractTag(sys3, "cc_version=")
	if ver3 != ver1 {
		t.Fatalf("turn 3 cc_version differs: turn1=%q turn3=%q", ver1, ver3)
	}
	if got := ojson.GetBytes(body3, "system.1").Raw; got != agent1 {
		t.Fatalf("turn 3 system.1 differs from turn 1")
	}
	if got := ojson.GetBytes(body3, "messages.0").Raw; got != msg1User {
		t.Fatalf("turn 3 messages.0 differs from turn 1")
	}
	if got := ojson.GetBytes(body3, "messages.1").Raw; got != msg1Sys {
		t.Fatalf("turn 3 messages.1 differs from turn 1")
	}
	prompt3 := extractTag(sys3, "cc_prompt_id=")
	if prompt3 == "" || prompt3 == prompt2 || prompt3 == prompt1 {
		t.Fatalf("turn 3 cc_prompt_id must advance to a fresh UUID: turn1=%q turn2=%q turn3=%q", prompt1, prompt2, prompt3)
	}
	if !strings.Contains(sys3, "cc_prev_req=req_upstream_3;") {
		t.Fatalf("turn 3 missing chained cc_prev_req=req_upstream_3;: %s", sys3)
	}
	if got := ojson.GetBytes(body3, "diagnostics.previous_message_id").String(); got != "msg_3" {
		t.Fatalf("turn 3 diagnostics.previous_message_id = %q, want msg_3", got)
	}
	if !strings.Contains(sys3, "cc_prompt_index=3; cc_turn_index=3; cc_exact_input=true;") {
		t.Fatalf("turn 3 counters/exact_input unexpected: %s", sys3)
	}
	if !bytes.Equal(body3, body3Repeat) {
		t.Fatalf("repeated turn 3 body differs:\nTurn 3:        %s\nTurn 3 repeat: %s", string(body3), string(body3Repeat))
	}
}

// TestClaudeCloakedStreamingPrefixStability asserts that streaming requests also produce
// identical upstream bodies on repeated requests, including fully draining the stream.
func TestClaudeCloakedStreamingPrefixStability(t *testing.T) {
	var capturedBodies [][]byte
	call := 0
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		body, errRead := io.ReadAll(req.Body)
		if errRead != nil {
			t.Fatal(errRead)
		}
		capturedBodies = append(capturedBodies, body)
		call++
		sse := fmt.Sprintf("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_%d\",\"type\":\"message\",\"model\":\"claude-opus-5\",\"role\":\"assistant\",\"content\":[]}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n", call)
		header := make(http.Header)
		header.Set("Content-Type", "text/event-stream")
		header.Set("request-id", fmt.Sprintf("req_upstream_%d", call))
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     header,
			Body:       io.NopCloser(strings.NewReader(sse)),
			Request:    req,
		}, nil
	})

	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	auth := &cliproxyauth.Auth{
		ID:         "test-cloaked-stream-oauth",
		Attributes: map[string]string{"api_key": "sk-ant-oat-test-stream-oauth-key"},
		Metadata: map[string]any{
			"account_uuid": "11111111-2222-4333-8444-555555555555",
			claudeauth.ClaudeDeviceIDsMetadataKey: []string{
				"0000000000000000000000000000000000000000000000000000000000000001",
			},
		},
	}
	exec := NewClaudeExecutor(&config.Config{})
	options := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatClaude,
		Stream:       true,
	}

	payload1 := `{
		"model": "claude-opus-5",
		"system": [{"type": "text", "text": "system instructions", "cache_control": {"type": "ephemeral"}}],
		"messages": [{"role": "user", "content": "Say OK."}],
		"max_tokens": 100
	}`

	resp1, err1 := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-5", Payload: []byte(payload1)}, options)
	if err1 != nil {
		t.Fatalf("stream 1 failed: %v", err1)
	}
	// Fully drain stream 1 chunks to trigger completion and commit continuity state
	if resp1 != nil && resp1.Chunks != nil {
		for range resp1.Chunks {
		}
	}

	resp2, err2 := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-5", Payload: []byte(payload1)}, options)
	if err2 != nil {
		t.Fatalf("stream 2 failed: %v", err2)
	}
	if resp2 != nil && resp2.Chunks != nil {
		for range resp2.Chunks {
		}
	}

	if len(capturedBodies) != 2 {
		t.Fatalf("expected 2 captured bodies, got %d", len(capturedBodies))
	}

	if !bytes.Equal(capturedBodies[0], capturedBodies[1]) {
		t.Fatalf("streaming request bodies differ:\nBody 1: %s\nBody 2: %s", string(capturedBodies[0]), string(capturedBodies[1]))
	}
}

// TestClaudeCloakedOpenAIFormatPrefixStability verifies that requests arriving in OpenAI format
// (such as from LiteLLM or OpenAI client SDKs) translated to Claude produce 100% byte-identical
// upstream request bodies on repeated requests.
func TestClaudeCloakedOpenAIFormatPrefixStability(t *testing.T) {
	var capturedBodies [][]byte
	call := 0
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		body, errRead := io.ReadAll(req.Body)
		if errRead != nil {
			t.Fatal(errRead)
		}
		capturedBodies = append(capturedBodies, body)
		call++
		sse := fmt.Sprintf("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_%d\",\"type\":\"message\",\"model\":\"claude-opus-5\",\"role\":\"assistant\",\"content\":[{\"type\":\"text\",\"text\":\"OK\"}]}}\n\nevent: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n", call)
		header := make(http.Header)
		header.Set("Content-Type", "text/event-stream")
		header.Set("request-id", fmt.Sprintf("req_upstream_%d", call))
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     header,
			Body:       io.NopCloser(strings.NewReader(sse)),
			Request:    req,
		}, nil
	})

	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	auth := &cliproxyauth.Auth{
		ID:         "test-cloaked-openai-oauth",
		Attributes: map[string]string{"api_key": "sk-ant-oat-test-openai-key"},
		Metadata: map[string]any{
			"account_uuid": "11111111-2222-4333-8444-555555555555",
			claudeauth.ClaudeDeviceIDsMetadataKey: []string{
				"0000000000000000000000000000000000000000000000000000000000000001",
			},
		},
	}
	exec := NewClaudeExecutor(&config.Config{})
	options := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatOpenAI,
	}

	openaiPayload := []byte(`{
		"model": "claude-opus-5",
		"messages": [
			{"role": "system", "content": "You are a helpful assistant."},
			{"role": "user", "content": "Say OK."}
		]
	}`)

	req1 := cliproxyexecutor.Request{Model: "claude-opus-5", Payload: openaiPayload}
	if _, err := exec.Execute(ctx, auth, req1, options); err != nil {
		t.Fatalf("openai req 1 failed: %v", err)
	}

	req2 := cliproxyexecutor.Request{Model: "claude-opus-5", Payload: openaiPayload}
	if _, err := exec.Execute(ctx, auth, req2, options); err != nil {
		t.Fatalf("openai req 2 failed: %v", err)
	}

	if len(capturedBodies) != 2 {
		t.Fatalf("expected 2 captured bodies, got %d", len(capturedBodies))
	}

	if !bytes.Equal(capturedBodies[0], capturedBodies[1]) {
		t.Fatalf("openai format upstream bodies differ:\nBody 1: %s\nBody 2: %s", string(capturedBodies[0]), string(capturedBodies[1]))
	}
}

// TestClaudeCloakedToolContinuationPreservesExplicitPromptID verifies that when a turn
// is initiated with an explicit cc_prompt_id, subsequent tool_result continuations that omit
// billing tags preserve that exact explicit prompt ID from continuity state.
func TestClaudeCloakedToolContinuationPreservesExplicitPromptID(t *testing.T) {
	var capturedBodies [][]byte
	call := 0
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		body, errRead := io.ReadAll(req.Body)
		if errRead != nil {
			t.Fatal(errRead)
		}
		capturedBodies = append(capturedBodies, body)
		call++
		response := fmt.Sprintf(`{"id":"msg_%d","type":"message","model":"claude-opus-5","role":"assistant","content":[{"type":"text","text":"OK"}],"usage":{"input_tokens":10,"output_tokens":2}}`, call)
		header := make(http.Header)
		header.Set("Content-Type", "application/json")
		header.Set("request-id", fmt.Sprintf("req_upstream_%d", call))
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     header,
			Body:       io.NopCloser(strings.NewReader(response)),
			Request:    req,
		}, nil
	})

	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	auth := &cliproxyauth.Auth{
		ID:         "test-cloaked-explicit-prompt-oauth",
		Attributes: map[string]string{"api_key": "sk-ant-oat-test-explicit-prompt-key", "cloak_mode": "always"},
		Metadata: map[string]any{
			"account_uuid": "11111111-2222-4333-8444-555555555555",
			claudeauth.ClaudeDeviceIDsMetadataKey: []string{
				"0000000000000000000000000000000000000000000000000000000000000001",
			},
		},
	}
	exec := NewClaudeExecutor(&config.Config{})
	options := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatClaude,
		Headers:      http.Header{"Session-Id": []string{"sess-explicit-tool-1"}},
	}

	explicitUUID := "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	turn1Payload := []byte(`{
		"model": "claude-opus-5",
		"system": [
			{"type": "text", "text": "x-anthropic-billing-header: cc_version=2.1.258.000; cc_entrypoint=cli; cch=00000; cc_prompt_id=` + explicitUUID + `;"}
		],
		"messages": [{"role": "user", "content": "run tool"}]
	}`)

	if _, err := exec.Execute(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-5", Payload: turn1Payload}, options); err != nil {
		t.Fatalf("turn 1 failed: %v", err)
	}

	// Turn 1.1 tool result continuation (without any billing header)
	turn1ToolPayload := []byte(`{
		"model": "claude-opus-5",
		"messages": [
			{"role": "user", "content": "run tool"},
			{"role": "assistant", "content": [{"type": "tool_use", "id": "t1", "name": "bash", "input": {}}]},
			{"role": "user", "content": [{"type": "tool_result", "tool_use_id": "t1", "content": "output"}]}
		]
	}`)

	if _, err := exec.Execute(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-5", Payload: turn1ToolPayload}, options); err != nil {
		t.Fatalf("turn 1.1 failed: %v", err)
	}

	if len(capturedBodies) != 2 {
		t.Fatalf("expected 2 captured bodies, got %d", len(capturedBodies))
	}

	sysTool := ojson.GetBytes(capturedBodies[1], "system.0.text").String()
	promptTool := extractTag(sysTool, "cc_prompt_id=")
	if promptTool != explicitUUID {
		t.Fatalf("tool continuation lost explicit prompt ID: got %q, want %q", promptTool, explicitUUID)
	}
}

// TestClaudeCloakedColdStartToolContinuationUsesDeterministicPromptID verifies that when
// a tool continuation arrives on a cold start (no prior committed session state, e.g. after a failure),
// it deterministically resolves promptID based on the conversation anchor rather than
// adopting an uncommitted random UUID.
func TestClaudeCloakedColdStartToolContinuationUsesDeterministicPromptID(t *testing.T) {
	var capturedBodies [][]byte
	call := 0
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		body, errRead := io.ReadAll(req.Body)
		if errRead != nil {
			t.Fatal(errRead)
		}
		capturedBodies = append(capturedBodies, body)
		call++
		header := make(http.Header)
		header.Set("Content-Type", "application/json")
		header.Set("request-id", fmt.Sprintf("req_upstream_%d", call))

		// First call fails (e.g. 500 error, uncommitted state)
		if call == 1 {
			return &http.Response{
				StatusCode: http.StatusInternalServerError,
				Header:     header,
				Body:       io.NopCloser(strings.NewReader(`{"error":{"type":"api_error","message":"temporary failure"}}`)),
				Request:    req,
			}, nil
		}

		response := fmt.Sprintf(`{"id":"msg_%d","type":"message","model":"claude-opus-5","role":"assistant","content":[{"type":"text","text":"OK"}],"usage":{"input_tokens":10,"output_tokens":2}}`, call)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     header,
			Body:       io.NopCloser(strings.NewReader(response)),
			Request:    req,
		}, nil
	})

	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	auth := &cliproxyauth.Auth{
		ID:         "test-cloaked-cold-start-tool-oauth",
		Attributes: map[string]string{"api_key": "sk-ant-oat-test-cold-start-key", "cloak_mode": "always"},
		Metadata: map[string]any{
			"account_uuid": "11111111-2222-4333-8444-555555555555",
			claudeauth.ClaudeDeviceIDsMetadataKey: []string{
				"0000000000000000000000000000000000000000000000000000000000000001",
			},
		},
	}
	exec := NewClaudeExecutor(&config.Config{})
	options := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatClaude,
	}

	// Cold start tool continuation turn: ending in tool_result without preceding request on this instance
	toolPayload := []byte(`{
		"model": "claude-opus-5",
		"messages": [
			{"role": "user", "content": "run tool"},
			{"role": "assistant", "content": [{"type": "tool_use", "id": "t1", "name": "bash", "input": {}}]},
			{"role": "user", "content": [{"type": "tool_result", "tool_use_id": "t1", "content": "output"}]}
		]
	}`)

	req1 := cliproxyexecutor.Request{Model: "claude-opus-5", Payload: toolPayload}
	// First execution fails (uncommitted)
	_, _ = exec.Execute(ctx, auth, req1, options)

	// Repeated cold start tool continuation retry
	req2 := cliproxyexecutor.Request{Model: "claude-opus-5", Payload: toolPayload}
	if _, err := exec.Execute(ctx, auth, req2, options); err != nil {
		t.Fatalf("cold start tool continuation retry failed: %v", err)
	}

	if len(capturedBodies) != 2 {
		t.Fatalf("expected 2 captured bodies, got %d", len(capturedBodies))
	}

	sys1 := ojson.GetBytes(capturedBodies[0], "system.0.text").String()
	sys2 := ojson.GetBytes(capturedBodies[1], "system.0.text").String()
	p1 := extractTag(sys1, "cc_prompt_id=")
	p2 := extractTag(sys2, "cc_prompt_id=")
	if p1 == "" || p1 != p2 {
		t.Fatalf("cold start tool continuation prompt IDs differ between failure and retry: %q != %q", p1, p2)
	}
}

func TestClaudeCloakedTopLevelCacheControl_Issue7366(t *testing.T) {
	newCloakedOAuthEnv := func(t *testing.T) (context.Context, *cliproxyauth.Auth, *ClaudeExecutor, *[][]byte) {
		t.Helper()
		var capturedBodies [][]byte
		call := 0
		transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			body, errRead := io.ReadAll(req.Body)
			if errRead != nil {
				t.Fatal(errRead)
			}
			capturedBodies = append(capturedBodies, body)
			call++
			response := fmt.Sprintf(`{"id":"msg_%d","type":"message","model":"claude-opus-5-5","role":"assistant","content":[{"type":"text","text":"OK"}],"usage":{"input_tokens":10,"output_tokens":2}}`, call)
			header := make(http.Header)
			header.Set("Content-Type", "application/json")
			header.Set("request-id", fmt.Sprintf("req_issue7366_%d", call))
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     header,
				Body:       io.NopCloser(strings.NewReader(response)),
				Request:    req,
			}, nil
		})
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
		auth := &cliproxyauth.Auth{
			ID:         "test-issue7366-oauth",
			Attributes: map[string]string{"api_key": "sk-ant-oat-test-issue7366-key"},
			Metadata: map[string]any{
				"account_uuid": "11111111-2222-4333-8444-555555555555",
				claudeauth.ClaudeDeviceIDsMetadataKey: []string{
					"0000000000000000000000000000000000000000000000000000000000000001",
				},
			},
		}
		return ctx, auth, NewClaudeExecutor(&config.Config{}), &capturedBodies
	}

	t.Run("Error1_SingleTurnBareTopLevelCacheControlNoTTLMismatch", func(t *testing.T) {
		ctx, auth, exec, captured := newCloakedOAuthEnv(t)
		payload := []byte(`{"model":"claude-opus-5-5","max_tokens":64,"cache_control":{"type":"ephemeral"},"system":[{"type":"text","text":"You are a helpful assistant.","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":[{"type":"text","text":"What time is it?"}]}]}`)
		opts := cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatClaude,
			Headers:      http.Header{"Anthropic-Version": []string{"2023-06-01"}},
		}
		if _, err := exec.Execute(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-5-5", Payload: payload}, opts); err != nil {
			t.Fatalf("Execute() error = %v", err)
		}
		if len(*captured) != 1 {
			t.Fatalf("captured %d bodies, want 1", len(*captured))
		}
		seenBody := (*captured)[0]
		if ojson.GetBytes(seenBody, "cache_control").Exists() {
			t.Fatalf("expected top-level cache_control to be materialized and removed on cloaked request, got body: %s", seenBody)
		}
		if got := ojson.GetBytes(seenBody, "system.1.cache_control.ttl").String(); got != "1h" {
			t.Fatalf("system.1.cache_control.ttl = %q, want 1h: %s", got, seenBody)
		}
		if got := ojson.GetBytes(seenBody, "messages.0.content.1.cache_control.ttl").String(); got != "1h" {
			t.Fatalf("messages.0.content.1.cache_control.ttl = %q, want 1h: %s", got, seenBody)
		}
		if got := ojson.GetBytes(seenBody, "messages.1.content.0.cache_control.ttl").String(); got != "1h" {
			t.Fatalf("messages.1.content.0.cache_control.ttl = %q, want 1h: %s", got, seenBody)
		}
	})

	t.Run("Error2_ToolResultTurnWith1hTopLevelCacheControlStaysWithin4Breakpoints", func(t *testing.T) {
		ctx, auth, exec, captured := newCloakedOAuthEnv(t)
		payload := []byte(`{"model":"claude-opus-5-5","max_tokens":64,"cache_control":{"type":"ephemeral","ttl":"1h"},"system":[{"type":"text","text":"You are a helpful assistant.","cache_control":{"type":"ephemeral","ttl":"1h"}}],"tools":[{"name":"get_time","description":"Returns the current time.","input_schema":{"type":"object","properties":{}}}],"messages":[{"role":"user","content":[{"type":"text","text":"What time is it?"}]},{"role":"assistant","content":[{"type":"tool_use","id":"toolu_01","name":"get_time","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_01","content":"12:00"}]}]}`)
		opts := cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatClaude,
			Headers:      http.Header{"Anthropic-Version": []string{"2023-06-01"}},
		}
		if _, err := exec.Execute(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-5-5", Payload: payload}, opts); err != nil {
			t.Fatalf("Execute() error = %v", err)
		}
		if len(*captured) != 1 {
			t.Fatalf("captured %d bodies, want 1", len(*captured))
		}
		seenBody := (*captured)[0]
		if ojson.GetBytes(seenBody, "cache_control").Exists() {
			t.Fatalf("expected top-level cache_control to be materialized onto last cacheable block and removed, got body: %s", seenBody)
		}
		if total := countCacheControls(seenBody); total != 4 {
			t.Fatalf("total cache_control count = %d, want 4: %s", total, seenBody)
		}
		for _, path := range []string{
			"system.1.cache_control.ttl",
			"messages.0.content.1.cache_control.ttl",
			"messages.1.content.0.cache_control.ttl",
			"messages.3.content.0.cache_control.ttl",
		} {
			if got := ojson.GetBytes(seenBody, path).String(); got != "1h" {
				t.Fatalf("%s = %q, want 1h: %s", path, got, seenBody)
			}
		}
	})

	t.Run("StreamPath_MaterializesTopLevelCacheControlAndStaysWithin4Breakpoints", func(t *testing.T) {
		var seenBody []byte
		transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			var errRead error
			seenBody, errRead = io.ReadAll(req.Body)
			if errRead != nil {
				t.Fatal(errRead)
			}
			header := make(http.Header)
			header.Set("Content-Type", "text/event-stream")
			sse := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_s1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-opus-5-5\"}}\n\nevent: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     header,
				Body:       io.NopCloser(strings.NewReader(sse)),
				Request:    req,
			}, nil
		})
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
		auth := &cliproxyauth.Auth{
			ID:         "test-issue7366-stream-oauth",
			Attributes: map[string]string{"api_key": "sk-ant-oat-test-issue7366-stream-key"},
			Metadata: map[string]any{
				"account_uuid": "11111111-2222-4333-8444-555555555555",
				claudeauth.ClaudeDeviceIDsMetadataKey: []string{
					"0000000000000000000000000000000000000000000000000000000000000001",
				},
			},
		}
		exec := NewClaudeExecutor(&config.Config{})
		payload := []byte(`{"model":"claude-opus-5-5","max_tokens":64,"stream":true,"cache_control":{"type":"ephemeral","ttl":"1h"},"system":[{"type":"text","text":"You are a helpful assistant.","cache_control":{"type":"ephemeral","ttl":"1h"}}],"tools":[{"name":"get_time","description":"Returns the current time.","input_schema":{"type":"object","properties":{}}}],"messages":[{"role":"user","content":[{"type":"text","text":"What time is it?"}]},{"role":"assistant","content":[{"type":"tool_use","id":"toolu_01","name":"get_time","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_01","content":"12:00"}]}]}`)
		res, err := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-5-5", Payload: payload}, cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatClaude,
			Headers:      http.Header{"Anthropic-Version": []string{"2023-06-01"}},
		})
		if err != nil {
			t.Fatalf("ExecuteStream() error = %v", err)
		}
		if res != nil && res.Chunks != nil {
			for range res.Chunks {
			}
		}
		if ojson.GetBytes(seenBody, "cache_control").Exists() {
			t.Fatalf("expected top-level cache_control to be removed in stream path, got: %s", seenBody)
		}
		if total := countCacheControls(seenBody); total != 4 {
			t.Fatalf("total cache_control count = %d, want 4: %s", total, seenBody)
		}
	})

	t.Run("DirectAPIKeyPassthroughPreservesTopLevelCacheControlWithoutSyntheticBlocks", func(t *testing.T) {
		var seenBody []byte
		transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			seenBody, _ = io.ReadAll(req.Body)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"id":"msg_direct","type":"message","model":"claude-opus-5-5","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`)),
				Request:    req,
			}, nil
		})
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
		auth := &cliproxyauth.Auth{
			Attributes: map[string]string{
				"api_key":  "sk-ant-api03-direct-top-cc-test",
				"base_url": "https://api.anthropic.com",
			},
		}
		payload := []byte(`{"model":"claude-opus-5-5","max_tokens":32,"cache_control":{"type":"ephemeral"},"system":[{"type":"text","text":"caller system"}],"messages":[{"role":"user","content":"hello"}]}`)
		if _, err := NewClaudeExecutor(&config.Config{}).Execute(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-5-5", Payload: payload}, cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatClaude,
			Headers:      http.Header{"User-Agent": {"custom-sdk/1.0"}},
		}); err != nil {
			t.Fatalf("Execute() error = %v", err)
		}
		if got := ojson.GetBytes(seenBody, "cache_control.type").String(); got != "ephemeral" {
			t.Fatalf("direct API key top-level cache_control.type = %q, want ephemeral: %s", got, seenBody)
		}
		if ojson.GetBytes(seenBody, "system.0.cache_control").Exists() || ojson.GetBytes(seenBody, "messages.0.content.0.cache_control").Exists() {
			t.Fatalf("direct API key request with top-level cache_control must not gain synthetic block breakpoints: %s", seenBody)
		}
	})

	t.Run("HelpersRespectAndMaterializeTopLevelCacheControl", func(t *testing.T) {
		withScope := []byte(`{"cache_control":{"type":"ephemeral","scope":"global"},"system":"Sys","messages":[{"role":"user","content":"Hello"}]}`)
		ensured := ensureCacheControl(withScope)
		if ojson.GetBytes(ensured, "cache_control").Exists() {
			t.Fatalf("ensureCacheControl should remove materialized top-level cache_control: %s", ensured)
		}
		if got := ojson.GetBytes(ensured, "messages.0.content.0.cache_control.scope").String(); got != "global" {
			t.Fatalf("messages.0.content.0.cache_control.scope = %q, want global: %s", got, ensured)
		}

		// When top-level cache_control remains (e.g. direct call to enforceCacheControlLimit / upgrade / normalize / strip),
		// helpers still account for it.
		fiveMarkers := []byte(`{
			"cache_control":{"type":"ephemeral"},
			"system":[
				{"type":"text","text":"s0","cache_control":{"type":"ephemeral"}},
				{"type":"text","text":"s1","cache_control":{"type":"ephemeral"}}
			],
			"messages":[{
				"role":"user",
				"content":[
					{"type":"text","text":"m0","cache_control":{"type":"ephemeral"}},
					{"type":"text","text":"m1","cache_control":{"type":"ephemeral"}}
				]
			}]
		}`)
		limited := enforceCacheControlLimit(fiveMarkers, 4)
		if total := countCacheControls(limited); total != 4 {
			t.Fatalf("countCacheControls(limited) = %d, want 4: %s", total, limited)
		}
		upgraded := upgradeClaudeCacheControlTTL(limited, claudeCacheControlTTL1h)
		if got := ojson.GetBytes(upgraded, "cache_control.ttl").String(); got != "1h" {
			t.Fatalf("top-level cache_control.ttl after upgrade = %q, want 1h: %s", got, upgraded)
		}
		stripped := stripClaudeCacheControlTTL(upgraded)
		if ojson.GetBytes(stripped, "cache_control.ttl").Exists() {
			t.Fatalf("top-level cache_control.ttl should be stripped: %s", stripped)
		}
		mixedOrder := []byte(`{
			"cache_control":{"type":"ephemeral","ttl":"1h"},
			"messages":[{"role":"user","content":[{"type":"text","text":"m0","cache_control":{"type":"ephemeral"}}]}]
		}`)
		normalized := normalizeCacheControlTTL(mixedOrder)
		if ojson.GetBytes(normalized, "cache_control.ttl").Exists() {
			t.Fatalf("normalizeCacheControlTTL must downgrade top-level 1h TTL after a 5m block: %s", normalized)
		}
	})
}
