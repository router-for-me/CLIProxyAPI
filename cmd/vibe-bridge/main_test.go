package main

import (
	"bufio"
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
)

func TestVibeBridgeChat(t *testing.T) {
	var calls int
	agent := testPrompter(func(_ context.Context, prompt string, emit func(string) error) (agentReply, error) {
		calls++
		if !strings.HasPrefix(prompt, "Answer the final user message") ||
			!strings.Contains(prompt, `"content":"\u0040/private.txt"`) ||
			!strings.Contains(prompt, `"role":"system","content":"Be brief"`) {
			t.Errorf("unexpected prompt: %s", prompt)
		}
		if err := emit("Hello"); err != nil {
			return agentReply{}, err
		}
		if err := emit(" from Vibe"); err != nil {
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
	if calls != 0 {
		t.Fatal("invalid request reached the agent")
	}
	if rec := request("test-token", ""); rec.Code != http.StatusOK ||
		ojson.GetBytes(rec.Body.Bytes(), "choices.0.message.content").String() != "Hello from Vibe" ||
		ojson.GetBytes(rec.Body.Bytes(), "usage.prompt_tokens_details.cached_tokens").Int() != 2 {
		t.Fatalf("nonstreaming HTTP %d: %s", rec.Code, rec.Body)
	}
	rec := request("test-token", `,"stream":true,"stream_options":{"include_usage":true}`)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "text/event-stream" {
		t.Fatalf("streaming HTTP %d: %s", rec.Code, rec.Body)
	}
	events := strings.Split(strings.TrimSpace(rec.Body.String()), "\n\n")
	if len(events) != 6 || events[5] != "data: [DONE]" {
		t.Fatalf("unexpected stream events: %s", rec.Body)
	}
	if ojson.Get(strings.TrimPrefix(events[4], "data: "), "usage.total_tokens").Int() != 10 {
		t.Fatalf("missing usage event: %s", rec.Body)
	}
}

func TestVibeBridgeQuotaFailureDoesNotStartStream(t *testing.T) {
	agent := testPrompter(func(context.Context, string, func(string) error) (agentReply, error) {
		failure := &acpError{Code: -31001}
		failure.Data.Reason = "usage_limit"
		return agentReply{}, failure
	})
	handler := (&openAIHandler{token: "test-token", agent: agent, slots: make(chan struct{}, 2)}).routes()
	rec := testChat(handler, "test-token", `{"model":"vibe-code","messages":[{"role":"user","content":"hello"}],"stream":true}`)
	if rec.Code != http.StatusTooManyRequests || ojson.GetBytes(rec.Body.Bytes(), "error.code").String() != "insufficient_quota" {
		t.Fatalf("HTTP %d: %s", rec.Code, rec.Body)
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

type testPrompter func(context.Context, string, func(string) error) (agentReply, error)

func (f testPrompter) prompt(ctx context.Context, text string, emit func(string) error) (agentReply, error) {
	return f(ctx, text, emit)
}
