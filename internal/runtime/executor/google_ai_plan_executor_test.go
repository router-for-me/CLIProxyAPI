package executor

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"google.golang.org/protobuf/encoding/protowire"
)

// planTestSignature builds a replay-safe protobuf_field_2 Gemini thought
// signature (outer field 2 wrapping field 1 payload), the shape the
// Interactions route sanitizer keeps.
func planTestSignature() string {
	var inner []byte
	inner = protowire.AppendTag(inner, 1, protowire.BytesType)
	inner = protowire.AppendBytes(inner, []byte{0x01, 0x0c, 0x39, 0xd6, 0xc7, 0x34})
	var outer []byte
	outer = protowire.AppendTag(outer, 2, protowire.BytesType)
	outer = protowire.AppendBytes(outer, inner)
	return base64.StdEncoding.EncodeToString(outer)
}

// planSSE is the mock upstream response for a turn that emits a signed thought
// followed by a function call.
func planSSE(signature string) string {
	var b strings.Builder
	b.WriteString("event: step.start\ndata: {\"index\":0,\"step\":{\"type\":\"thought\"},\"event_type\":\"step.start\"}\n\n")
	b.WriteString("event: step.delta\ndata: {\"index\":0,\"delta\":{\"content\":{\"text\":\"thinking\",\"type\":\"text\"},\"type\":\"thought_summary\"},\"event_type\":\"step.delta\"}\n\n")
	b.WriteString("event: step.delta\ndata: {\"index\":0,\"delta\":{\"signature\":\"" + signature + "\",\"type\":\"thought_signature\"},\"event_type\":\"step.delta\"}\n\n")
	b.WriteString("event: step.stop\ndata: {\"index\":0,\"event_type\":\"step.stop\"}\n\n")
	b.WriteString("event: step.start\ndata: {\"index\":1,\"step\":{\"id\":\"call_1\",\"type\":\"function_call\",\"name\":\"lookup\",\"arguments\":{\"q\":\"x\"}},\"event_type\":\"step.start\"}\n\n")
	b.WriteString("event: step.stop\ndata: {\"index\":1,\"event_type\":\"step.stop\"}\n\n")
	b.WriteString("event: interaction.completed\ndata: {\"interaction\":{\"id\":\"interaction_1\",\"status\":\"completed\",\"object\":\"interaction\",\"model\":\"gemini-4-neon\"},\"event_type\":\"interaction.completed\"}\n\n")
	return b.String()
}

func TestGoogleAIPlanExecutorTwoTurnSignatureReplay(t *testing.T) {
	signature := planTestSignature()
	var bodies [][]byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1beta/interactions:createPerUserQuota" {
			t.Errorf("path = %q, want /v1beta/interactions:createPerUserQuota", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if got := r.Header.Get("Authorization"); got != "Bearer plan-token" {
			t.Errorf("Authorization = %q, want Bearer plan-token", got)
		}
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Errorf("read upstream body: %v", errRead)
			return
		}
		bodies = append(bodies, body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(planSSE(signature)))
	}))
	defer server.Close()

	exec := NewGoogleAIPlanExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		ID:         "google-ai-plan-auth",
		Provider:   "google-ai-plan",
		Attributes: map[string]string{"base_url": server.URL},
		Metadata: map[string]any{
			"access_token": "plan-token",
			"expires":      time.Now().Add(time.Hour).Format(time.RFC3339),
		},
	}

	runStream := func(payload []byte) [][]byte {
		result, errExecute := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "gemini-4-neon",
			Payload: payload,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatOpenAIResponse,
			ResponseFormat:  sdktranslator.FormatOpenAIResponse,
			Stream:          true,
			OriginalRequest: payload,
		})
		if errExecute != nil {
			t.Fatalf("ExecuteStream() error = %v", errExecute)
		}
		var chunks [][]byte
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				t.Fatalf("stream chunk error: %v", chunk.Err)
			}
			if len(chunk.Payload) > 0 {
				chunks = append(chunks, chunk.Payload)
			}
		}
		return chunks
	}

	// Turn 1: a user message and a tool. The upstream must receive a stateless
	// Interactions request and answer with a signed thought plus a function call.
	turn1 := []byte(`{
		"model":"gemini-4-neon",
		"instructions":"be brief",
		"stream":true,
		"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"look up x"}]}],
		"tools":[{"type":"function","name":"lookup","parameters":{"type":"object","properties":{"q":{"type":"string"}}}}]
	}`)
	turn1Chunks := runStream(turn1)
	if len(bodies) != 1 {
		t.Fatalf("upstream request count = %d, want 1", len(bodies))
	}
	if got := ojson.GetBytesNoCopy(bodies[0], "store").Bool(); got {
		t.Fatalf("turn 1 store = %v, want false. Body: %s", got, string(bodies[0]))
	}
	if got := ojson.GetBytesNoCopy(bodies[0], "system_instruction").String(); got != "be brief" {
		t.Fatalf("turn 1 system_instruction = %q, want be brief. Body: %s", got, string(bodies[0]))
	}
	if !ojson.GetBytesNoCopy(bodies[0], "tools.0.name").Exists() {
		t.Fatalf("turn 1 upstream body has no tools. Body: %s", string(bodies[0]))
	}

	// The client extracts the signed reasoning item from the turn 1 events.
	replayed := ""
	for _, chunk := range turn1Chunks {
		if !strings.Contains(string(chunk), "encrypted_content") {
			continue
		}
		for _, line := range strings.Split(string(chunk), "\n") {
			if !strings.HasPrefix(strings.TrimSpace(line), "data:") {
				continue
			}
			data := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "data:"))
			if ojson.GetBytesNoCopy([]byte(data), "item.encrypted_content").String() != "" {
				replayed = ojson.GetBytesNoCopy([]byte(data), "item.encrypted_content").String()
			}
		}
	}
	if replayed != signature {
		t.Fatalf("client did not receive the signed reasoning item: encrypted_content = %q, want %q", replayed, signature)
	}

	// Turn 2: the tool result plus the reasoning item the client kept.
	turn2 := []byte(`{
		"model":"gemini-4-neon",
		"instructions":"be brief",
		"stream":true,
		"input":[
			{"type":"message","role":"user","content":[{"type":"input_text","text":"look up x"}]},
			{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"thinking"}],"encrypted_content":"` + replayed + `"},
			{"type":"function_call","name":"lookup","call_id":"call_1","arguments":"{\"q\":\"x\"}"},
			{"type":"function_call_output","call_id":"call_1","output":"{\"ok\":true}"}
		],
		"tools":[{"type":"function","name":"lookup","parameters":{"type":"object","properties":{"q":{"type":"string"}}}}]
	}`)
	runStream(turn2)
	if len(bodies) != 2 {
		t.Fatalf("upstream request count = %d, want 2", len(bodies))
	}
	turn2Body := bodies[1]
	for path, want := range map[string]string{
		"input.1.type":      "thought",
		"input.1.signature": replayed,
		"input.2.type":      "function_call",
		"input.2.id":        "call_1",
		"input.3.type":      "function_result",
		"input.3.call_id":   "call_1",
	} {
		if got := ojson.GetBytesNoCopy(turn2Body, path).String(); got != want {
			t.Fatalf("turn 2 %s = %q, want %q. Body: %s", path, got, want, string(turn2Body))
		}
	}
	if got := ojson.GetBytesNoCopy(turn2Body, "store").Bool(); got {
		t.Fatalf("turn 2 store = %v, want false. Body: %s", got, string(turn2Body))
	}
}

func TestGoogleAIPlanExecutorDailyLimitDrivesQuotaCooldown(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "3600")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"code":429,"message":"Daily limit reached for gemini-4-neon","status":"RESOURCE_EXHAUSTED"}}`))
	}))
	defer server.Close()

	exec := NewGoogleAIPlanExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		ID:         "google-ai-plan-auth",
		Provider:   "google-ai-plan",
		Attributes: map[string]string{"base_url": server.URL},
		Metadata: map[string]any{
			"access_token": "plan-token",
			"expires":      time.Now().Add(time.Hour).Format(time.RFC3339),
		},
	}
	payload := []byte(`{"model":"gemini-4-neon","input":[{"type":"user_input","content":[{"type":"text","text":"hi"}]}],"stream":true}`)
	_, errExecute := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "gemini-4-neon",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatInteractions,
		ResponseFormat:  sdktranslator.FormatInteractions,
		Stream:          true,
		OriginalRequest: payload,
	})
	if errExecute == nil {
		t.Fatal("ExecuteStream() error = nil, want daily-limit error")
	}
	if !strings.Contains(errExecute.Error(), "Daily limit") {
		t.Fatalf("ExecuteStream() error = %v, want daily-limit message", errExecute)
	}
	var status statusErr
	if !errors.As(errExecute, &status) {
		t.Fatalf("ExecuteStream() error %T is not a status error", errExecute)
	}
	if status.code != http.StatusTooManyRequests {
		t.Fatalf("status code = %d, want 429", status.code)
	}
	if status.retryAfter == nil || *status.retryAfter < 3500*time.Second {
		t.Fatalf("retryAfter = %v, want the upstream Retry-After to drive the quota cooldown", status.retryAfter)
	}
}
