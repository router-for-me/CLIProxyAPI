package executor

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	kiroauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/kiro"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func kiroTestFrame(eventType, payload string) []byte {
	var hb bytes.Buffer
	for _, h := range [][2]string{{":message-type", "event"}, {":event-type", eventType}} {
		hb.WriteByte(byte(len(h[0])))
		hb.WriteString(h[0])
		hb.WriteByte(7)
		_ = binary.Write(&hb, binary.BigEndian, uint16(len(h[1])))
		hb.WriteString(h[1])
	}
	total := 12 + hb.Len() + len(payload) + 4
	frame := binary.BigEndian.AppendUint32(nil, uint32(total))
	frame = binary.BigEndian.AppendUint32(frame, uint32(hb.Len()))
	frame = binary.BigEndian.AppendUint32(frame, crc32.ChecksumIEEE(frame[:8]))
	frame = append(append(frame, hb.Bytes()...), payload...)
	return binary.BigEndian.AppendUint32(frame, crc32.ChecksumIEEE(frame))
}

type kiroCapture struct {
	mu     sync.Mutex
	bodies [][]byte
	header http.Header
	path   string
}

func (c *kiroCapture) last() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.bodies[len(c.bodies)-1]
}

// newKiroTestServer answers with handler(callIndex) or a default text reply.
func newKiroTestServer(t *testing.T, respond func(call int, w http.ResponseWriter)) (*httptest.Server, *kiroCapture) {
	t.Helper()
	capture := &kiroCapture{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		capture.mu.Lock()
		capture.bodies = append(capture.bodies, body)
		capture.header = r.Header.Clone()
		capture.path = r.URL.Path
		call := len(capture.bodies) - 1
		capture.mu.Unlock()
		if respond != nil {
			respond(call, w)
			return
		}
		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		// Write frames in two halves to exercise frame reassembly over HTTP.
		stream := append(kiroTestFrame("assistantResponseEvent", `{"content":"Hello "}`), kiroTestFrame("assistantResponseEvent", `{"content":"world"}`)...)
		stream = append(stream, kiroTestFrame("metadataEvent", `{"tokenUsage":{"uncachedInputTokens":11,"outputTokens":3,"totalTokens":14}}`)...)
		_, _ = w.Write(stream[:7])
		w.(http.Flusher).Flush()
		_, _ = w.Write(stream[7:])
	}))
	t.Cleanup(server.Close)
	return server, capture
}

func newKiroTestAuth(serverURL, authMethod string) *cliproxyauth.Auth {
	meta := map[string]any{
		"type":          "kiro",
		"access_token":  "kiro-access",
		"refresh_token": "kiro-refresh",
		"expired":       time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		"auth_method":   authMethod,
		"profile_arn":   "arn:aws:codewhisperer:us-east-1:123:profile/P",
	}
	if authMethod == "IdC" {
		meta["client_id"], meta["client_secret"] = "cid", "secret"
	}
	return &cliproxyauth.Auth{ID: "kiro-test.json", Provider: "kiro", Attributes: map[string]string{"base_url": serverURL}, Metadata: meta}
}

const kiroTestClaudeRequest = `{"model":"claude-sonnet-5","max_tokens":1024,"system":"sys","messages":[{"role":"user","content":"hi"}]}`

func TestKiroExecutorStreamClaudeHeadersAndPayloadBarrier(t *testing.T) {
	server, capture := newKiroTestServer(t, nil)
	cfg := &config.Config{Payload: config.PayloadConfig{
		Override: []config.PayloadRule{{Models: []config.PayloadModelRule{{Name: "claude-sonnet-5"}}, Params: map[string]any{"agentMode": "spec", "conversationState.chatTriggerType": "AUTO"}}},
		Filter:   []config.PayloadFilterRule{{Models: []config.PayloadModelRule{{Name: "claude-sonnet-5"}}, Params: []string{"profileArn"}}},
	}}
	exec := NewKiroExecutor(cfg)
	req := cliproxyexecutor.Request{Model: "claude-sonnet-5", Payload: []byte(kiroTestClaudeRequest)}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, Stream: true}

	result, err := exec.ExecuteStream(context.Background(), newKiroTestAuth(server.URL, "IdC"), req, opts)
	if err != nil {
		t.Fatal(err)
	}
	var sse strings.Builder
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatal(chunk.Err)
		}
		sse.Write(chunk.Payload)
	}

	if capture.path != "/generateAssistantResponse/" {
		t.Fatalf("path = %q", capture.path)
	}
	for name, want := range map[string]string{
		"Authorization":               "Bearer kiro-access",
		"X-Amz-Target":                "KiroRuntimeService.GenerateAssistantResponse",
		"Content-Type":                "application/x-amz-json-1.0",
		"Accept":                      "application/vnd.amazon.eventstream",
		"Tokentype":                   "SSO_OIDC",
		"X-Amzn-Codewhisperer-Optout": "true",
	} {
		if got := capture.header.Get(name); got != want {
			t.Fatalf("header %s = %q, want %q", name, got, want)
		}
	}
	if ua := capture.header.Get("User-Agent"); !strings.HasPrefix(ua, "kiro-ide/") {
		t.Fatalf("User-Agent = %q", ua)
	}

	body := capture.last()
	if got := ojson.GetBytes(body, "agentMode").String(); got != "spec" {
		t.Fatalf("payload override not applied to final Kiro payload: agentMode=%q\n%s", got, body)
	}
	if got := ojson.GetBytes(body, "conversationState.chatTriggerType").String(); got != "AUTO" {
		t.Fatalf("nested override not applied: %q", got)
	}
	if ojson.GetBytes(body, "profileArn").Exists() {
		t.Fatalf("payload filter not applied: %s", body)
	}
	if got := ojson.GetBytes(body, "conversationState.currentMessage.userInputMessage.content").String(); got != "hi" {
		t.Fatalf("current message = %q", got)
	}

	out := sse.String()
	for _, want := range []string{"event: message_start", `"text":"Hello "`, `"text":"world"`, `"stop_reason":"end_turn"`, `"output_tokens":3`, "event: message_stop"} {
		if !strings.Contains(out, want) {
			t.Fatalf("stream missing %s:\n%s", want, out)
		}
	}
}

func TestKiroExecutorNonStreamOpenAIChat(t *testing.T) {
	server, capture := newKiroTestServer(t, nil)
	exec := NewKiroExecutor(&config.Config{})
	req := cliproxyexecutor.Request{Model: "claude-sonnet-5", Payload: []byte(`{"model":"claude-sonnet-5","messages":[{"role":"system","content":"sys"},{"role":"user","content":"hi"}]}`)}
	resp, err := exec.Execute(context.Background(), newKiroTestAuth(server.URL, "social"), req, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI})
	if err != nil {
		t.Fatal(err)
	}
	if capture.header.Get("TokenType") != "" {
		t.Fatalf("social auth sent TokenType %q", capture.header.Get("TokenType"))
	}
	if got := ojson.GetBytes(capture.last(), "conversationState.history.0.userInputMessage.content").String(); got != "sys" {
		t.Fatalf("system prompt not in history: %s", capture.last())
	}
	if got := ojson.GetBytes(resp.Payload, "object").String(); got != "chat.completion" {
		t.Fatalf("response not translated to OpenAI: %s", resp.Payload)
	}
	if got := ojson.GetBytes(resp.Payload, "choices.0.message.content").String(); got != "Hello world" {
		t.Fatalf("content = %q\n%s", got, resp.Payload)
	}
}

func TestKiroExecutorMapsUpstreamErrors(t *testing.T) {
	cases := []struct {
		status int
		body   string
		want   int
	}{
		{http.StatusForbidden, `{"__type":"com.amazon.aws.codewhisperer#AccessDeniedException","message":"The bearer token included in the request is invalid."}`, http.StatusUnauthorized},
		{http.StatusBadRequest, `{"__type":"com.amazon.aws.codewhisperer#ThrottlingException","message":"Too many requests"}`, http.StatusTooManyRequests},
		{http.StatusBadRequest, `{"__type":"com.amazon.aws.codewhisperer#ValidationException","message":"Improperly formed request."}`, http.StatusBadRequest},
		{http.StatusInternalServerError, `oops`, http.StatusInternalServerError},
	}
	for _, tc := range cases {
		server, _ := newKiroTestServer(t, func(_ int, w http.ResponseWriter) {
			w.WriteHeader(tc.status)
			_, _ = w.Write([]byte(tc.body))
		})
		_, err := NewKiroExecutor(&config.Config{}).Execute(context.Background(), newKiroTestAuth(server.URL, "social"),
			cliproxyexecutor.Request{Model: "claude-sonnet-5", Payload: []byte(kiroTestClaudeRequest)}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude})
		var se statusErr
		if !errors.As(err, &se) || se.StatusCode() != tc.want {
			t.Fatalf("status %d body %s: err = %v, want status %d", tc.status, tc.body, err, tc.want)
		}
	}
}

func TestKiroExecutorStreamExceptionFrameBecomesError(t *testing.T) {
	server, _ := newKiroTestServer(t, func(_ int, w http.ResponseWriter) {
		_, _ = w.Write(kiroTestFrame("assistantResponseEvent", `{"content":"partial"}`))
		_, _ = w.Write(kiroTestFrame("throttlingError", `{"message":"slow down"}`))
	})
	result, err := NewKiroExecutor(&config.Config{}).ExecuteStream(context.Background(), newKiroTestAuth(server.URL, "social"),
		cliproxyexecutor.Request{Model: "claude-sonnet-5", Payload: []byte(kiroTestClaudeRequest)}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, Stream: true})
	if err != nil {
		t.Fatal(err)
	}
	var streamErr error
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			streamErr = chunk.Err
		}
	}
	var se statusErr
	if !errors.As(streamErr, &se) || se.StatusCode() != http.StatusTooManyRequests {
		t.Fatalf("stream error = %v, want 429", streamErr)
	}
}

func TestKiroExecutorRetriesWithoutReasoningOnInvalidSignature(t *testing.T) {
	server, capture := newKiroTestServer(t, func(call int, w http.ResponseWriter) {
		if call == 0 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"__type":"#ValidationException","message":"Invalid signature","reason":"THINKING_SIGNATURE_INVALID"}`))
			return
		}
		_, _ = w.Write(kiroTestFrame("assistantResponseEvent", `{"content":"ok"}`))
	})
	payload := `{"model":"claude-sonnet-5","messages":[{"role":"user","content":"a"},{"role":"assistant","content":[{"type":"thinking","thinking":"t","signature":"bad"},{"type":"text","text":"b"}]},{"role":"user","content":"c"}]}`
	cfg := &config.Config{Payload: config.PayloadConfig{Override: []config.PayloadRule{{Models: []config.PayloadModelRule{{Name: "claude-sonnet-5"}}, Params: map[string]any{"agentMode": "spec"}}}}}
	_, err := NewKiroExecutor(cfg).Execute(context.Background(), newKiroTestAuth(server.URL, "social"),
		cliproxyexecutor.Request{Model: "claude-sonnet-5", Payload: []byte(payload)}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude})
	if err != nil {
		t.Fatal(err)
	}
	if len(capture.bodies) != 2 {
		t.Fatalf("calls = %d, want 2", len(capture.bodies))
	}
	if !ojson.GetBytes(capture.bodies[0], "conversationState.history.1.assistantResponseMessage.reasoningContent").Exists() {
		t.Fatalf("first attempt should replay reasoning: %s", capture.bodies[0])
	}
	if ojson.GetBytes(capture.bodies[1], "conversationState.history.1.assistantResponseMessage.reasoningContent").Exists() {
		t.Fatalf("retry kept reasoning: %s", capture.bodies[1])
	}
	if got := ojson.GetBytes(capture.bodies[1], "agentMode").String(); got != "spec" {
		t.Fatalf("payload config not applied to retry payload: %q", got)
	}
}

func TestKiroExecutorPrepareRequestAuthOnlyWhenExpired(t *testing.T) {
	exec := NewKiroExecutor(&config.Config{})
	auth := newKiroTestAuth("http://unused", "social")
	if exec.ShouldPrepareRequestAuth(auth) {
		t.Fatal("fresh token should not need preparation")
	}
	auth.Metadata["expired"] = time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	if !exec.ShouldPrepareRequestAuth(auth) {
		t.Fatal("expired token should be refreshed before the request")
	}
}

func TestKiroRuntimeURLBuilderIDUsesCodeWhisperer(t *testing.T) {
	builder := kiroauth.Token{AuthMethod: kiroauth.AuthMethodIdC}
	if got := kiroRuntimeURL(nil, builder); got != "https://codewhisperer.us-east-1.amazonaws.com/generateAssistantResponse/" {
		t.Fatalf("Builder ID URL = %q", got)
	}
	profiled := kiroauth.Token{AuthMethod: kiroauth.AuthMethodSocial, ProfileArn: "arn:aws:codewhisperer:eu-central-1:1:profile/x"}
	if got := kiroRuntimeURL(nil, profiled); got != "https://runtime.eu-central-1.kiro.dev/generateAssistantResponse/" {
		t.Fatalf("profiled URL = %q", got)
	}
}

func TestKiroExecutorToolCallCutOffIsAnError(t *testing.T) {
	server, _ := newKiroTestServer(t, func(_ int, w http.ResponseWriter) {
		_, _ = w.Write(kiroTestFrame("toolUseEvent", `{"toolUseId":"tu1","name":"read_file","input":"{\"pa"}`))
	})
	auth := newKiroTestAuth(server.URL, "social")
	req := cliproxyexecutor.Request{Model: "claude-sonnet-5", Payload: []byte(kiroTestClaudeRequest)}
	var se statusErr
	if _, err := NewKiroExecutor(&config.Config{}).Execute(context.Background(), auth, req, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude}); !errors.As(err, &se) || se.StatusCode() != http.StatusBadGateway {
		t.Fatalf("non-stream error = %v, want 502", err)
	}
	result, err := NewKiroExecutor(&config.Config{}).ExecuteStream(context.Background(), auth, req, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, Stream: true})
	if err != nil {
		t.Fatal(err)
	}
	var streamErr error
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			streamErr = chunk.Err
		}
	}
	if !errors.As(streamErr, &se) || se.StatusCode() != http.StatusBadGateway {
		t.Fatalf("stream error = %v, want 502", streamErr)
	}
}
