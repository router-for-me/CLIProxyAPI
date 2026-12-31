package main

import (
	"bufio"
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
)

func TestVibeBridgeChat(t *testing.T) {
	var calls int
	var lastOpts promptOptions
	agent := testPrompter(func(_ context.Context, prompt string, opts promptOptions, emit func(agentChunk) error) (agentReply, error) {
		calls++
		lastOpts = opts
		if !strings.HasPrefix(prompt, "Answer the final user message") ||
			!strings.Contains(prompt, `"content":"\u0040/private.txt"`) ||
			!strings.Contains(prompt, `"role":"system","content":"Be brief"`) {
			t.Errorf("unexpected prompt: %s", prompt)
		}
		if err := emit(agentChunk{Kind: chunkThought, Text: "Thinking..."}); err != nil {
			return agentReply{}, err
		}
		if err := emit(agentChunk{Kind: chunkText, Text: "Hello"}); err != nil {
			return agentReply{}, err
		}
		if err := emit(agentChunk{Kind: chunkText, Text: " from Vibe"}); err != nil {
			return agentReply{}, err
		}
		return agentReply{
			StopReason: "end_turn", Usage: &agentUsage{InputTokens: 7, OutputTokens: 3, TotalTokens: 10, CachedReadTokens: 2},
		}, nil
	})
	handler := (&openAIHandler{token: "test-token", agent: agent, slots: make(chan struct{}, 2)}).routes()
	request := func(token, options string) *httptest.ResponseRecorder {
		t.Helper()
		return testChat(handler, token, `{"model":"vibe-code","messages":[{"role":"system","content":"Be brief"},{"role":"user","content":[{"type":"text","text":"@/private.txt"}]}]`+options+`}`)
	}
	if rec := request("wrong", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized request returned %d", rec.Code)
	}
	if rec := request("test-token", `,"tools":[{"type":"function"}]`); rec.Code != http.StatusBadRequest {
		t.Fatalf("tool request returned %d, want explicit bad request", rec.Code)
	}
	if rec := request("test-token", `,"response_format":{"type":"json_object"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("json_object response_format returned %d, want explicit bad request", rec.Code)
	}
	if rec := request("test-token", `,"n":2`); rec.Code != http.StatusBadRequest {
		t.Fatalf("n=2 returned %d, want explicit bad request", rec.Code)
	}
	if rec := request("test-token", `,"max_tokens":0`); rec.Code != http.StatusBadRequest {
		t.Fatalf("max_tokens=0 returned %d, want explicit bad request", rec.Code)
	}
	if calls != 0 {
		t.Fatal("invalid request reached the agent")
	}

	// Standard OpenAI client parameters (temperature, top_p, reasoning_effort, max_completion_tokens, response_format=text)
	// should be accepted rather than breaking CLIProxyAPI and OpenAI SDK callers.
	rec := request("test-token", `,"temperature":0.7,"top_p":0.9,"reasoning_effort":"medium","max_completion_tokens":256,"response_format":{"type":"text"}`)
	if rec.Code != http.StatusOK ||
		ojson.GetBytes(rec.Body.Bytes(), "choices.0.message.content").String() != "Hello from Vibe" ||
		ojson.GetBytes(rec.Body.Bytes(), "choices.0.message.reasoning_content").String() != "Thinking..." ||
		ojson.GetBytes(rec.Body.Bytes(), "usage.prompt_tokens_details.cached_tokens").Int() != 2 {
		t.Fatalf("nonstreaming HTTP %d: %s", rec.Code, rec.Body)
	}
	if lastOpts.MaxTokens != 256 {
		t.Fatalf("got MaxTokens=%d, want 256", lastOpts.MaxTokens)
	}

	rec = request("test-token", `,"stream":true,"stream_options":{"include_usage":true}`)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "text/event-stream" {
		t.Fatalf("streaming HTTP %d: %s", rec.Code, rec.Body)
	}
	events := strings.Split(strings.TrimSpace(rec.Body.String()), "\n\n")
	if len(events) != 7 || events[6] != "data: [DONE]" {
		t.Fatalf("unexpected stream events (%d): %s", len(events), rec.Body)
	}
	if ojson.Get(strings.TrimPrefix(events[1], "data: "), "choices.0.delta.reasoning_content").String() != "Thinking..." {
		t.Fatalf("missing reasoning_content delta: %s", events[1])
	}
	if ojson.Get(strings.TrimPrefix(events[5], "data: "), "usage.total_tokens").Int() != 10 {
		t.Fatalf("missing usage event: %s", rec.Body)
	}
}

func TestVibeBridgeQuotaFailureDoesNotStartStream(t *testing.T) {
	agent := testPrompter(func(context.Context, string, promptOptions, func(agentChunk) error) (agentReply, error) {
		failure := &acpError{Code: -31001, Message: "Rate limit exceeded"}
		failure.Data.Reason = "usage_limit"
		return agentReply{}, failure
	})
	handler := (&openAIHandler{token: "test-token", agent: agent, slots: make(chan struct{}, 2)}).routes()
	rec := testChat(handler, "test-token", `{"model":"vibe-code","messages":[{"role":"user","content":"hello"}],"stream":true}`)
	if rec.Code != http.StatusTooManyRequests || ojson.GetBytes(rec.Body.Bytes(), "error.code").String() != "insufficient_quota" {
		t.Fatalf("HTTP %d: %s", rec.Code, rec.Body)
	}
}

func TestAgentFailureMapping(t *testing.T) {
	cases := []struct {
		code       int
		wantStatus int
		wantCode   string
	}{
		{-32000, http.StatusBadGateway, "vibe_auth_required"},
		{-32602, http.StatusBadRequest, "invalid_request"},
		{-31001, http.StatusTooManyRequests, "rate_limit_exceeded"},
		{-31002, http.StatusBadGateway, "vibe_configuration_error"},
		{-31003, http.StatusBadRequest, "conversation_limit_exceeded"},
		{-31004, http.StatusBadRequest, "context_length_exceeded"},
		{-31005, http.StatusBadRequest, "content_policy_violation"},
	}
	for _, tc := range cases {
		status, problem := agentFailure(&acpError{Code: tc.code, Message: "detail"})
		if status != tc.wantStatus || problem.Code != tc.wantCode {
			t.Errorf("code %d -> (%d, %q), want (%d, %q)", tc.code, status, problem.Code, tc.wantStatus, tc.wantCode)
		}
	}
}

func TestOpenAIUsageComputesMissingTotal(t *testing.T) {
	usage := openAIUsage(&agentUsage{InputTokens: 12, OutputTokens: 8})
	if usage["total_tokens"] != 20 {
		t.Fatalf("got total_tokens=%v, want 20", usage["total_tokens"])
	}
}

func TestVibeEnvironment(t *testing.T) {
	parent := []string{
		"PATH=/usr/bin",
		"MISTRAL_API_KEY=secret",
		"VIBE_BRIDGE_TOKEN=bridge-secret",
		"VIBE_ACTIVE_MODEL=old-model",
	}
	env := vibeEnvironment(parent, "devstral-2")
	for _, entry := range env {
		if strings.HasPrefix(entry, "MISTRAL_API_KEY=") ||
			strings.HasPrefix(entry, "VIBE_BRIDGE_TOKEN=") ||
			entry == "VIBE_ACTIVE_MODEL=old-model" ||
			strings.HasPrefix(entry, "VIBE_DEFAULT_APPROVAL_POLICY=") {
			t.Fatalf("unexpected env entry: %s", entry)
		}
	}
	if !slices.Contains(env, "VIBE_ACTIVE_MODEL=devstral-2") {
		t.Fatalf("missing VIBE_ACTIVE_MODEL override: %v", env)
	}
	if !slices.Contains(env, "VIBE_OUTSIDE_WORKDIR=deny") {
		t.Fatalf("missing VIBE_OUTSIDE_WORKDIR=deny: %v", env)
	}
}

func TestTailBuffer(t *testing.T) {
	buf := &tailBuffer{max: 5}
	_, _ = buf.Write([]byte("abc"))
	_, _ = buf.Write([]byte("defgh"))
	if got := buf.String(); got != "defgh" {
		t.Fatalf("got %q, want %q", got, "defgh")
	}
	_, _ = buf.Write([]byte("12"))
	if got := buf.String(); got != "fgh12" {
		t.Fatalf("got %q, want %q", got, "fgh12")
	}
}

func TestACPConnectionRejectsAgentPermission(t *testing.T) {
	var writes bytes.Buffer
	out := strings.NewReader(`{"jsonrpc":"2.0","method":"session/request_permission","id":"p1","params":{}}
{"jsonrpc":"2.0","id":1,"result":{"stopReason":"end_turn","usage":{"inputTokens":7,"outputTokens":3,"totalTokens":10}}}
`)
	rpc := acpConnection{in: &writes, out: bufio.NewScanner(out)}
	var reply agentReply
	if err := rpc.call("session/prompt", map[string]string{"sessionId": "s1"}, &reply, nil); err != nil {
		t.Fatal(err)
	}
	if reply.StopReason != "end_turn" || reply.Usage == nil || reply.Usage.TotalTokens != 10 {
		t.Fatalf("unexpected reply %+v", reply)
	}
	written := strings.Split(strings.TrimSpace(writes.String()), "\n")
	if len(written) != 2 || !json.Valid([]byte(written[1])) ||
		ojson.Get(written[1], "id").String() != "p1" ||
		ojson.Get(written[1], "result.outcome.outcome").String() != "cancelled" {
		t.Fatalf("permission was not cancelled: %s", writes.String())
	}
}

func testChat(handler http.Handler, token, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	handler.ServeHTTP(rec, req)
	return rec
}

type testPrompter func(context.Context, string, promptOptions, func(agentChunk) error) (agentReply, error)

func (f testPrompter) prompt(ctx context.Context, text string, opts promptOptions, emit func(agentChunk) error) (agentReply, error) {
	return f(ctx, text, opts, emit)
}
