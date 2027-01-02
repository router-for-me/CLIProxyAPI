package executor

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestCapGeminiMaxOutputTokensUsesOutputTokenLimit(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{name: "integer above limit", raw: "500000"},
		{name: "fractional above limit", raw: "65536.5"},
		{name: "huge scientific float", raw: "1e30"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(`{"generationConfig":{"maxOutputTokens":` + tc.raw + `,"temperature":0.2},"contents":[]}`)
			out := capGeminiMaxOutputTokens(body, "gemini-3.1-pro-preview")
			if got := ojson.GetBytes(out, "generationConfig.maxOutputTokens").Raw; got != "65536" {
				t.Fatalf("maxOutputTokens raw = %q, want 65536; out=%s", got, out)
			}
			if got := ojson.GetBytes(out, "generationConfig.temperature").Float(); got != 0.2 {
				t.Fatalf("temperature = %v, want 0.2", got)
			}
		})
	}
}

func TestCapGeminiMaxOutputTokensLeavesAllowedOrUnknown(t *testing.T) {
	tests := []struct {
		name  string
		model string
		body  []byte
		want  int64
	}{
		{
			name:  "allowed value",
			model: "gemini-3.1-pro-preview",
			body:  []byte(`{"generationConfig":{"maxOutputTokens":64000}}`),
			want:  64000,
		},
		{
			name:  "unknown model",
			model: "custom-gemini-model",
			body:  []byte(`{"generationConfig":{"maxOutputTokens":500000}}`),
			want:  500000,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := capGeminiMaxOutputTokens(tt.body, tt.model)
			if got := ojson.GetBytes(out, "generationConfig.maxOutputTokens").Int(); got != tt.want {
				t.Fatalf("maxOutputTokens = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestGeminiExecutorExecuteCapsMaxOutputTokensBeforeUpstream(t *testing.T) {
	var upstreamMaxOutputTokens int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read request body: %v", err)
		}
		upstreamMaxOutputTokens = ojson.GetBytes(body, "generationConfig.maxOutputTokens").Int()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1,"totalTokenCount":2}}`))
	}))
	defer server.Close()

	exec := NewGeminiExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{Attributes: map[string]string{
		"api_key":  "test-key",
		"base_url": server.URL,
	}}
	req := cliproxyexecutor.Request{
		Model:   "gemini-3.1-pro-preview",
		Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"maxOutputTokens":500000}}`),
	}

	if _, err := exec.Execute(context.Background(), auth, req, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini}); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if upstreamMaxOutputTokens != 65536 {
		t.Fatalf("upstream maxOutputTokens = %d, want 65536", upstreamMaxOutputTokens)
	}
}

func TestGeminiExecutorExecutePrependsLeadingUser(t *testing.T) {
	var upstreamBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Fatalf("read request body: %v", errRead)
		}
		upstreamBody = append([]byte(nil), body...)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1,"totalTokenCount":2}}`))
	}))
	defer server.Close()

	executor := NewGeminiExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{Attributes: map[string]string{
		"api_key":  "test-key",
		"base_url": server.URL,
	}}
	request := cliproxyexecutor.Request{
		Model: "gemini-3.7-flash",
		Payload: []byte(`{"contents":[` +
			`{"role":"model","parts":[{"functionCall":{"name":"lookup","args":{"key":"value"}}}]},` +
			`{"role":"user","parts":[{"functionResponse":{"name":"lookup","response":{"result":"ok"}}}]}` +
			`]}`),
	}

	if _, errExecute := executor.Execute(context.Background(), auth, request, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini}); errExecute != nil {
		t.Fatalf("Execute() error = %v", errExecute)
	}
	contents := ojson.GetBytes(upstreamBody, "contents").Array()
	if len(contents) != 3 || contents[0].Get("role").String() != "user" || contents[1].Get("role").String() != "model" || contents[2].Get("role").String() != "user" {
		t.Fatalf("upstream roles malformed: %s", upstreamBody)
	}
	if got := contents[0].Get("parts.0.text").String(); got != "" {
		t.Fatalf("leading user prompt = %q, want empty string; body=%s", got, upstreamBody)
	}
}

func TestGeminiExecutorExecutePrependsLeadingUserForIssue4959ResponsesHistory(t *testing.T) {
	var upstreamBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Fatalf("read request body: %v", errRead)
		}
		upstreamBody = append([]byte(nil), body...)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1,"totalTokenCount":2}}`))
	}))
	defer server.Close()

	executor := NewGeminiExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{Attributes: map[string]string{
		"api_key":  "test-key",
		"base_url": server.URL,
	}}
	if _, errExecute := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "gemini-3.7-flash",
		Payload: issue4959ResponsesModelFirstPayload(),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse}); errExecute != nil {
		t.Fatalf("Execute() error = %v", errExecute)
	}
	assertIssue4959LeadingUserContents(t, ojson.GetBytes(upstreamBody, "contents").Array())
}

func TestGeminiExecutorExecuteAppendsTrailingUserForTrailingModelTurn(t *testing.T) {
	var upstreamBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Fatalf("read request body: %v", errRead)
		}
		upstreamBody = append([]byte(nil), body...)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1,"totalTokenCount":2}}`))
	}))
	defer server.Close()

	executor := NewGeminiExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{Attributes: map[string]string{
		"api_key":  "test-key",
		"base_url": server.URL,
	}}
	request := cliproxyexecutor.Request{
		Model: "gemini-3.7-flash",
		Payload: []byte(`{"contents":[` +
			`{"role":"user","parts":[{"text":"hello"}]},` +
			`{"role":"model","parts":[{"text":"answer"}]}` +
			`]}`),
	}

	if _, errExecute := executor.Execute(context.Background(), auth, request, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini}); errExecute != nil {
		t.Fatalf("Execute() error = %v", errExecute)
	}
	contents := ojson.GetBytes(upstreamBody, "contents").Array()
	if len(contents) != 3 || contents[0].Get("role").String() != "user" || contents[1].Get("role").String() != "model" || contents[2].Get("role").String() != "user" {
		t.Fatalf("upstream roles malformed: %s", upstreamBody)
	}
	if got := contents[2].Get("parts.0.text").String(); got != "" {
		t.Fatalf("trailing user prompt = %q, want empty string; body=%s", got, upstreamBody)
	}
}

func TestGeminiExecutorCountTokensPrependsLeadingUser(t *testing.T) {
	var upstreamBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Fatalf("read request body: %v", errRead)
		}
		upstreamBody = append([]byte(nil), body...)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"totalTokens":7}`))
	}))
	defer server.Close()

	executor := NewGeminiExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{Attributes: map[string]string{
		"api_key":  "test-key",
		"base_url": server.URL,
	}}
	request := cliproxyexecutor.Request{
		Model:   "gemini-3.7-flash",
		Payload: []byte(`{"contents":[{"role":"model","parts":[{"text":"prior output"}]}]}`),
	}

	ctx := cliproxyexecutor.WithUpstreamAttemptTracker(context.Background())
	if _, errCount := executor.CountTokens(ctx, auth, request, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini}); errCount != nil {
		t.Fatalf("CountTokens() error = %v", errCount)
	}
	if !cliproxyexecutor.UpstreamAttempted(ctx) {
		t.Fatal("CountTokens() did not mark the HTTP request as an upstream attempt")
	}
	contents := ojson.GetBytes(upstreamBody, "contents").Array()
	if len(contents) != 2 || contents[0].Get("role").String() != "user" || contents[1].Get("role").String() != "model" {
		t.Fatalf("countTokens roles malformed: %s", upstreamBody)
	}
	if text := contents[0].Get("parts.0.text"); !text.Exists() || text.String() != "" {
		t.Fatalf("countTokens synthetic user missing: %s", upstreamBody)
	}
	if got := contents[1].Get("parts.0.text").String(); got != "prior output" {
		t.Fatalf("countTokens model text = %q, want prior output; body=%s", got, upstreamBody)
	}

	request.Metadata = map[string]any{"action": "countTokens"}
	if _, errExecute := executor.Execute(context.Background(), auth, request, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini}); errExecute != nil {
		t.Fatalf("Execute(countTokens) error = %v", errExecute)
	}
	contents = ojson.GetBytes(upstreamBody, "contents").Array()
	if len(contents) != 2 || contents[0].Get("role").String() != "user" || contents[1].Get("role").String() != "model" {
		t.Fatalf("Execute(countTokens) roles malformed: %s", upstreamBody)
	}
}

func TestGeminiExecutorAppliesPayloadRulesAfterLeadingUserNormalization(t *testing.T) {
	var upstreamBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Fatalf("read request body: %v", errRead)
		}
		upstreamBody = append([]byte(nil), body...)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`))
	}))
	defer server.Close()

	executor := NewGeminiExecutor(&config.Config{Payload: config.PayloadConfig{Override: []config.PayloadRule{{
		Models: []config.PayloadModelRule{{Name: "gemini-3.7-flash", Protocol: "gemini"}},
		Params: map[string]any{"contents.0.parts.0.text": "payload override"},
	}}}})
	auth := &cliproxyauth.Auth{Attributes: map[string]string{
		"api_key":  "test-key",
		"base_url": server.URL,
	}}
	request := cliproxyexecutor.Request{
		Model: "gemini-3.7-flash",
		Payload: []byte(`{"contents":[` +
			`{"role":"model","parts":[{"text":"prior output"}]},` +
			`{"role":"user","parts":[{"text":"continue"}]}` +
			`]}`),
	}

	if _, errExecute := executor.Execute(context.Background(), auth, request, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini}); errExecute != nil {
		t.Fatalf("Execute() error = %v", errExecute)
	}
	contents := ojson.GetBytes(upstreamBody, "contents").Array()
	if len(contents) != 3 || contents[0].Get("role").String() != "user" || contents[1].Get("role").String() != "model" {
		t.Fatalf("upstream roles malformed: %s", upstreamBody)
	}
	if text := contents[0].Get("parts.0.text"); !text.Exists() || text.String() != "payload override" {
		t.Fatalf("payload override did not target final leading user: %s", upstreamBody)
	}
	if got := contents[1].Get("parts.0.text").String(); got != "prior output" {
		t.Fatalf("payload rule applied to %q, want unmodified original first model turn; body=%s", got, upstreamBody)
	}
}

func TestGeminiExecutorInteractionsWithGeminiAPIKeyUsesGeminiEndpoint(t *testing.T) {
	var gotPath string
	var gotRevision string
	var upstreamBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotRevision = r.Header.Get("Api-Revision")
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Fatalf("read request body: %v", errRead)
		}
		upstreamBody = body
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1,"totalTokenCount":2}}`))
	}))
	defer server.Close()

	exec := NewGeminiExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		Provider: "gemini",
		Attributes: map[string]string{
			"api_key":  "test-key",
			"base_url": server.URL,
		},
	}
	req := cliproxyexecutor.Request{
		Model:   "gemini-3.5-flash",
		Payload: []byte(`{"model":"gemini-3.5-flash","input":"hi"}`),
	}

	_, errExecute := exec.Execute(context.Background(), auth, req, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatInteractions,
		ResponseFormat: sdktranslator.FormatInteractions,
	})
	if errExecute != nil {
		t.Fatalf("Execute() error = %v", errExecute)
	}
	if gotPath != "/v1beta/models/gemini-3.5-flash:generateContent" {
		t.Fatalf("path = %q, want Gemini generateContent endpoint", gotPath)
	}
	if gotRevision != "" {
		t.Fatalf("Api-Revision = %q, want empty for Gemini protocol request", gotRevision)
	}
	if !ojson.GetBytes(upstreamBody, "contents.0.parts.0.text").Exists() {
		t.Fatalf("contents text missing from translated Gemini body: %s", string(upstreamBody))
	}
	if ojson.GetBytes(upstreamBody, "input").Exists() {
		t.Fatalf("raw interactions input exists in translated Gemini body: %s", string(upstreamBody))
	}
}

func TestGeminiExecutorNativeInteractionsUsesInteractionsEndpoint(t *testing.T) {
	var gotPath string
	var gotRevision string
	var gotModelExists bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotRevision = r.Header.Get("Api-Revision")
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Fatalf("read request body: %v", errRead)
		}
		gotModelExists = ojson.GetBytes(body, "model").Exists()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"interaction_1","object":"interaction","status":"completed","steps":[{"type":"model_output","content":[{"text":"ok"}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`))
	}))
	defer server.Close()

	exec := NewGeminiInteractionsExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		Provider: "gemini-interactions",
		Attributes: map[string]string{
			"api_key":  "test-key",
			"base_url": server.URL,
		},
	}
	req := cliproxyexecutor.Request{
		Model:   "agents/test-agent",
		Payload: []byte(`{"agent":"agents/test-agent","input":"hi"}`),
	}

	resp, errExecute := exec.Execute(context.Background(), auth, req, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatInteractions,
		ResponseFormat: sdktranslator.FormatInteractions,
	})
	if errExecute != nil {
		t.Fatalf("Execute() error = %v", errExecute)
	}
	if gotPath != "/v1beta/interactions" {
		t.Fatalf("path = %q, want /v1beta/interactions", gotPath)
	}
	if gotRevision != "2026-05-20" {
		t.Fatalf("Api-Revision = %q, want 2026-05-20", gotRevision)
	}
	if gotModelExists {
		t.Fatal("model field exists for agent-only request, want absent")
	}
	if got := ojson.GetBytes(resp.Payload, "id").String(); got != "interaction_1" {
		t.Fatalf("response id = %q, want interaction_1", got)
	}
}

func TestGeminiExecutorNativeInteractionsTranslatesOpenAIResponsesRequest(t *testing.T) {
	var gotPath string
	var upstreamBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Fatalf("read request body: %v", errRead)
		}
		upstreamBody = body
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"interaction_1","object":"interaction","status":"completed","steps":[{"type":"model_output","content":[{"text":"ok"}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`))
	}))
	defer server.Close()

	exec := NewGeminiInteractionsExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		Provider: "gemini-interactions",
		Attributes: map[string]string{
			"api_key":  "test-key",
			"base_url": server.URL,
		},
	}
	req := cliproxyexecutor.Request{
		Model: "gemini-3.1-flash-lite",
		Payload: []byte(`{
			"model":"gemini-3.1-flash-lite",
			"instructions":"be brief",
			"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}],
			"reasoning":{"effort":"high","summary":"auto"}
		}`),
	}

	resp, errExecute := exec.Execute(context.Background(), auth, req, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
	})
	if errExecute != nil {
		t.Fatalf("Execute() error = %v", errExecute)
	}
	if gotPath != "/v1beta/interactions" {
		t.Fatalf("path = %q, want /v1beta/interactions", gotPath)
	}
	if got := ojson.GetBytes(upstreamBody, "input.0.type").String(); got != "user_input" {
		t.Fatalf("input.0.type = %q, want user_input. Body: %s", got, string(upstreamBody))
	}
	if got := ojson.GetBytes(upstreamBody, "generation_config.thinking_level").String(); got != "high" {
		t.Fatalf("thinking_level = %q, want high. Body: %s", got, string(upstreamBody))
	}
	if got := ojson.GetBytes(resp.Payload, "output.0.content.0.text").String(); got != "ok" {
		t.Fatalf("response text = %q, want ok. Payload: %s", got, string(resp.Payload))
	}
}

func TestGeminiExecutorNativeInteractionsPayloadRulesUseResponsesFromProtocol(t *testing.T) {
	var upstreamBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Fatalf("read request body: %v", errRead)
		}
		upstreamBody = body
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"interaction_1","object":"interaction","status":"completed","steps":[{"type":"model_output","content":[{"text":"ok"}]}]}`))
	}))
	defer server.Close()

	exec := NewGeminiInteractionsExecutor(&config.Config{
		Payload: config.PayloadConfig{
			Override: []config.PayloadRule{
				{
					Models: []config.PayloadModelRule{
						{Name: "gemini-3.1-flash-lite", Protocol: "interactions", FromProtocol: "openai"},
					},
					Params: map[string]any{
						"generation_config.thinking_summaries": "wrong",
					},
				},
				{
					Models: []config.PayloadModelRule{
						{Name: "gemini-3.1-flash-lite", Protocol: "interactions", FromProtocol: "responses"},
					},
					Params: map[string]any{
						"generation_config.thinking_summaries": "detailed",
					},
				},
			},
		},
	})
	auth := &cliproxyauth.Auth{
		Provider: "gemini-interactions",
		Attributes: map[string]string{
			"api_key":  "test-key",
			"base_url": server.URL,
		},
	}
	req := cliproxyexecutor.Request{
		Model: "gemini-3.1-flash-lite",
		Payload: []byte(`{
			"model":"gemini-3.1-flash-lite",
			"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]
		}`),
	}

	_, errExecute := exec.Execute(context.Background(), auth, req, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
	})
	if errExecute != nil {
		t.Fatalf("Execute() error = %v", errExecute)
	}
	if got := ojson.GetBytes(upstreamBody, "generation_config.thinking_summaries").String(); got != "detailed" {
		t.Fatalf("thinking_summaries = %q, want detailed. Body: %s", got, string(upstreamBody))
	}
}

func TestGeminiExecutorNativeInteractionsTranslatesOpenAIChatRequest(t *testing.T) {
	var gotPath string
	var upstreamBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Fatalf("read request body: %v", errRead)
		}
		upstreamBody = body
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("event: interaction.created\ndata: {\"event_type\":\"interaction.created\",\"interaction\":{\"id\":\"i1\",\"model\":\"gemini-3.1-flash-lite\"}}\n\n"))
		_, _ = w.Write([]byte("event: step.start\ndata: {\"event_type\":\"step.start\",\"index\":0,\"step\":{\"type\":\"function_call\",\"id\":\"call_1\",\"name\":\"get_weather\",\"arguments\":{}}}\n\n"))
		_, _ = w.Write([]byte("event: step.delta\ndata: {\"event_type\":\"step.delta\",\"index\":0,\"delta\":{\"type\":\"arguments_delta\",\"arguments\":\"{\\\"location\\\":\\\"北京\\\"}\"}}\n\n"))
		_, _ = w.Write([]byte("event: step.stop\ndata: {\"event_type\":\"step.stop\",\"index\":0}\n\n"))
		_, _ = w.Write([]byte("event: interaction.completed\ndata: {\"event_type\":\"interaction.completed\",\"interaction\":{\"id\":\"i1\",\"status\":\"requires_action\",\"usage\":{\"total_input_tokens\":2,\"total_output_tokens\":3,\"total_tokens\":5}}}\n\n"))
	}))
	defer server.Close()

	exec := NewGeminiInteractionsExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		Provider: "gemini-interactions",
		Attributes: map[string]string{
			"api_key":  "test-key",
			"base_url": server.URL,
		},
	}
	req := cliproxyexecutor.Request{
		Model: "gemini-3.1-flash-lite",
		Payload: []byte(`{
			"model":"gemini-3.1-flash-lite",
			"stream":true,
			"messages":[{"role":"user","content":"今天北京的天气怎么样？"}],
			"tools":[{"type":"function","function":{"name":"get_weather","parameters":{"type":"object","properties":{"location":{"type":"string"}}}}}],
			"tool_choice":"auto"
		}`),
	}

	result, errExecute := exec.ExecuteStream(context.Background(), auth, req, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAI,
		ResponseFormat: sdktranslator.FormatOpenAI,
	})
	if errExecute != nil {
		t.Fatalf("ExecuteStream() error = %v", errExecute)
	}
	var toolStart []byte
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatalf("stream chunk error: %v", chunk.Err)
		}
		if ojson.GetBytes(chunk.Payload, "choices.0.delta.tool_calls.0.function.name").String() == "get_weather" {
			toolStart = chunk.Payload
		}
	}
	if gotPath != "/v1beta/interactions" {
		t.Fatalf("path = %q, want /v1beta/interactions", gotPath)
	}
	if got := ojson.GetBytes(upstreamBody, "input.0.content.0.text").String(); got != "今天北京的天气怎么样？" {
		t.Fatalf("translated request text = %q. Body: %s", got, string(upstreamBody))
	}
	if ojson.GetBytes(upstreamBody, "messages").Exists() {
		t.Fatalf("raw OpenAI messages should not be sent upstream: %s", string(upstreamBody))
	}
	if got := ojson.GetBytes(upstreamBody, "tools.0.type").String(); got != "function" {
		t.Fatalf("translated tool type = %q, want function. Body: %s", got, string(upstreamBody))
	}
	if got := ojson.GetBytes(upstreamBody, "generation_config.tool_choice").String(); got != "auto" {
		t.Fatalf("translated tool choice = %q, want auto. Body: %s", got, string(upstreamBody))
	}
	if toolStart == nil {
		t.Fatal("OpenAI tool call chunk not found")
	}
	if got := ojson.GetBytes(toolStart, "choices.0.delta.tool_calls.0.id").String(); got != "call_1" {
		t.Fatalf("tool call id = %q, want call_1. Payload: %s", got, string(toolStart))
	}
}

func TestGeminiExecutorNativeInteractionsPayloadDefaultsUseTranslatedOpenAIChatSource(t *testing.T) {
	var upstreamBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Fatalf("read request body: %v", errRead)
		}
		upstreamBody = body
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"interaction_1","object":"interaction","status":"completed","steps":[{"type":"model_output","content":[{"text":"ok"}]}]}`))
	}))
	defer server.Close()

	exec := NewGeminiInteractionsExecutor(&config.Config{
		Payload: config.PayloadConfig{
			Default: []config.PayloadRule{
				{
					Models: []config.PayloadModelRule{
						{Name: "gemini-3.1-flash-lite", Protocol: "interactions", FromProtocol: "openai"},
					},
					Params: map[string]any{
						"generation_config.temperature": 0.9,
						"generation_config.top_p":       0.8,
					},
				},
			},
		},
	})
	auth := &cliproxyauth.Auth{
		Provider: "gemini-interactions",
		Attributes: map[string]string{
			"api_key":  "test-key",
			"base_url": server.URL,
		},
	}
	req := cliproxyexecutor.Request{
		Model: "gemini-3.1-flash-lite",
		Payload: []byte(`{
			"model":"gemini-3.1-flash-lite",
			"messages":[{"role":"user","content":"hi"}],
			"temperature":0.2
		}`),
	}

	_, errExecute := exec.Execute(context.Background(), auth, req, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAI,
		ResponseFormat: sdktranslator.FormatOpenAI,
	})
	if errExecute != nil {
		t.Fatalf("Execute() error = %v", errExecute)
	}
	if got := ojson.GetBytes(upstreamBody, "generation_config.temperature").Float(); got != 0.2 {
		t.Fatalf("temperature = %v, want 0.2. Body: %s", got, string(upstreamBody))
	}
	if got := ojson.GetBytes(upstreamBody, "generation_config.top_p").Float(); got != 0.8 {
		t.Fatalf("top_p = %v, want default 0.8. Body: %s", got, string(upstreamBody))
	}
}

func TestGeminiExecutorNativeInteractionsTranslatesGeminiStreamResponse(t *testing.T) {
	var gotPath string
	var upstreamBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Fatalf("read request body: %v", errRead)
		}
		upstreamBody = body
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("event: interaction.created\ndata: {\"event_type\":\"interaction.created\",\"interaction\":{\"id\":\"i1\",\"model\":\"gemini-3.1-flash-lite\"}}\n\n"))
		_, _ = w.Write([]byte("event: step.start\ndata: {\"event_type\":\"step.start\",\"index\":0,\"step\":{\"type\":\"function_call\",\"id\":\"call_1\",\"signature\":\"sig_1\",\"name\":\"get_weather\",\"arguments\":{}}}\n\n"))
		_, _ = w.Write([]byte("event: step.delta\ndata: {\"event_type\":\"step.delta\",\"index\":0,\"delta\":{\"type\":\"arguments_delta\",\"arguments\":\"{\\\"location\\\":\\\"北京\\\"}\"}}\n\n"))
		_, _ = w.Write([]byte("event: step.stop\ndata: {\"event_type\":\"step.stop\",\"index\":0}\n\n"))
		_, _ = w.Write([]byte("event: interaction.completed\ndata: {\"event_type\":\"interaction.completed\",\"interaction\":{\"id\":\"i1\",\"status\":\"requires_action\",\"usage\":{\"total_input_tokens\":2,\"total_output_tokens\":3,\"total_tokens\":5,\"total_cached_tokens\":1},\"service_tier\":\"standard\",\"model\":\"gemini-3.1-flash-lite\"}}\n\n"))
		_, _ = w.Write([]byte("event: done\ndata: [DONE]\n\n"))
	}))
	defer server.Close()

	exec := NewGeminiInteractionsExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		Provider: "gemini-interactions",
		Attributes: map[string]string{
			"api_key":  "test-key",
			"base_url": server.URL,
		},
	}
	req := cliproxyexecutor.Request{
		Model: "gemini-3.1-flash-lite",
		Payload: []byte(`{
			"contents":[{"role":"user","parts":[{"text":"今天北京的天气怎么样？"}]}],
			"tools":[{"functionDeclarations":[{"name":"get_weather","parameters":{"type":"OBJECT","properties":{"location":{"type":"STRING"}},"required":["location"]}}]}]
		}`),
	}

	result, errExecute := exec.ExecuteStream(context.Background(), auth, req, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatGemini,
		ResponseFormat: sdktranslator.FormatGemini,
	})
	if errExecute != nil {
		t.Fatalf("ExecuteStream() error = %v", errExecute)
	}
	var callChunk []byte
	var finishChunk []byte
	chunkCount := 0
	for chunk := range result.Chunks {
		chunkCount++
		if chunk.Err != nil {
			t.Fatalf("stream chunk error: %v", chunk.Err)
		}
		if ojson.GetBytes(chunk.Payload, "event_type").Exists() {
			t.Fatalf("interactions payload leaked to Gemini response: %s", string(chunk.Payload))
		}
		if ojson.GetBytes(chunk.Payload, "candidates.0.content.parts.0.functionCall").Exists() {
			callChunk = chunk.Payload
		}
		if ojson.GetBytes(chunk.Payload, "candidates.0.finishReason").Exists() {
			finishChunk = chunk.Payload
		}
	}
	if gotPath != "/v1beta/interactions" {
		t.Fatalf("path = %q, want /v1beta/interactions", gotPath)
	}
	if ojson.GetBytes(upstreamBody, "contents").Exists() {
		t.Fatalf("raw Gemini contents should not be sent upstream: %s", string(upstreamBody))
	}
	if got := ojson.GetBytes(upstreamBody, "input.0.content.0.text").String(); got != "今天北京的天气怎么样？" {
		t.Fatalf("translated request text = %q. Body: %s", got, string(upstreamBody))
	}
	if chunkCount != 2 {
		t.Fatalf("stream chunk count = %d, want 2", chunkCount)
	}
	if callChunk == nil {
		t.Fatal("Gemini functionCall chunk not found")
	}
	if got := ojson.GetBytes(callChunk, "candidates.0.content.parts.0.functionCall.name").String(); got != "get_weather" {
		t.Fatalf("functionCall.name = %q, want get_weather. Payload: %s", got, string(callChunk))
	}
	if got := ojson.GetBytes(callChunk, "candidates.0.content.parts.0.functionCall.args.location").String(); got != "北京" {
		t.Fatalf("functionCall.args.location = %q, want 北京. Payload: %s", got, string(callChunk))
	}
	if got := ojson.GetBytes(callChunk, "candidates.0.content.parts.0.thoughtSignature").String(); got != "sig_1" {
		t.Fatalf("thoughtSignature = %q, want sig_1. Payload: %s", got, string(callChunk))
	}
	if finishChunk == nil {
		t.Fatal("Gemini finish chunk not found")
	}
	if got := ojson.GetBytes(finishChunk, "candidates.0.finishReason").String(); got != "STOP" {
		t.Fatalf("finishReason = %q, want STOP. Payload: %s", got, string(finishChunk))
	}
	if got := ojson.GetBytes(finishChunk, "usageMetadata.promptTokenCount").Int(); got != 2 {
		t.Fatalf("promptTokenCount = %d, want 2. Payload: %s", got, string(finishChunk))
	}
	if got := ojson.GetBytes(finishChunk, "usageMetadata.candidatesTokenCount").Int(); got != 3 {
		t.Fatalf("candidatesTokenCount = %d, want 3. Payload: %s", got, string(finishChunk))
	}
	if got := ojson.GetBytes(finishChunk, "usageMetadata.totalTokenCount").Int(); got != 5 {
		t.Fatalf("totalTokenCount = %d, want 5. Payload: %s", got, string(finishChunk))
	}
}

func TestNativeInteractionsSourceFormatAllowsSupportedEntryProtocols(t *testing.T) {
	supported := []sdktranslator.Format{
		sdktranslator.FormatInteractions,
		sdktranslator.FormatOpenAI,
		sdktranslator.FormatOpenAIResponse,
		sdktranslator.FormatClaude,
		sdktranslator.FormatGemini,
	}
	for _, format := range supported {
		if !nativeInteractionsSourceFormat(format) {
			t.Fatalf("nativeInteractionsSourceFormat(%q) = false, want true", format)
		}
	}
	for _, format := range []sdktranslator.Format{sdktranslator.FormatCodex, sdktranslator.FormatAntigravity} {
		if nativeInteractionsSourceFormat(format) {
			t.Fatalf("nativeInteractionsSourceFormat(%q) = true, want false", format)
		}
	}
}

func TestGeminiExecutorNativeInteractionsTranslatesClaudeRequest(t *testing.T) {
	var gotPath string
	var upstreamBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Fatalf("read request body: %v", errRead)
		}
		upstreamBody = body
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"interaction_1","object":"interaction","status":"completed","model":"gemini-3.1-flash-lite","steps":[{"type":"model_output","content":[{"type":"text","text":"ok"}]}],"usage":{"total_input_tokens":1,"total_output_tokens":1}}`))
	}))
	defer server.Close()

	exec := NewGeminiInteractionsExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		Provider: "gemini-interactions",
		Attributes: map[string]string{
			"api_key":  "test-key",
			"base_url": server.URL,
		},
	}
	req := cliproxyexecutor.Request{
		Model: "gemini-3.1-flash-lite",
		Payload: []byte(`{
			"model":"gemini-3.1-flash-lite",
			"max_tokens":1024,
			"tools":[{"name":"get_weather","description":"weather","input_schema":{"type":"object","properties":{"location":{"type":"string"}}}}],
			"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]
		}`),
	}

	resp, errExecute := exec.Execute(context.Background(), auth, req, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatClaude,
		ResponseFormat: sdktranslator.FormatClaude,
	})
	if errExecute != nil {
		t.Fatalf("Execute() error = %v", errExecute)
	}
	if gotPath != "/v1beta/interactions" {
		t.Fatalf("path = %q, want /v1beta/interactions", gotPath)
	}
	if got := ojson.GetBytes(upstreamBody, "input.0.content.0.text").String(); got != "hi" {
		t.Fatalf("translated request text = %q, want hi. Body: %s", got, string(upstreamBody))
	}
	if ojson.GetBytes(upstreamBody, "messages").Exists() {
		t.Fatalf("raw Claude messages should not be sent upstream: %s", string(upstreamBody))
	}
	if got := ojson.GetBytes(upstreamBody, "tools.0.type").String(); got != "function" {
		t.Fatalf("translated tool type = %q, want function. Body: %s", got, string(upstreamBody))
	}
	if got := ojson.GetBytes(resp.Payload, "content.0.text").String(); got != "ok" {
		t.Fatalf("response text = %q, want ok. Payload: %s", got, string(resp.Payload))
	}
	if got := ojson.GetBytes(resp.Payload, "usage.output_tokens").Int(); got != 1 {
		t.Fatalf("response output tokens = %d, want 1. Payload: %s", got, string(resp.Payload))
	}
}

func TestGeminiExecutorNativeInteractionsStripsClaudeToolIDsBeforeUpstream(t *testing.T) {
	var upstreamBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Fatalf("read request body: %v", errRead)
		}
		upstreamBody = append([]byte(nil), body...)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"interaction_1","object":"interaction","status":"completed","model":"gemini-3.6-flash","steps":[{"type":"model_output","content":[{"type":"text","text":"ok"}]}],"usage":{"total_input_tokens":1,"total_output_tokens":1}}`))
	}))
	defer server.Close()

	exec := NewGeminiInteractionsExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		Provider: "gemini-interactions",
		Attributes: map[string]string{
			"api_key":  "test-key",
			"base_url": server.URL,
		},
	}
	req := cliproxyexecutor.Request{
		Model: "gemini-3.6-flash",
		Payload: []byte(`{
			"model":"gemini-3.6-flash",
			"messages":[
				{"role":"user","content":[{"type":"text","text":"weather?","id":"txt_user"}]},
				{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"get_weather","input":{"location":"北京"}}]},
				{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"晴"}]}
			]
		}`),
	}

	if _, errExecute := exec.Execute(context.Background(), auth, req, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatClaude,
		ResponseFormat: sdktranslator.FormatClaude,
	}); errExecute != nil {
		t.Fatalf("Execute() error = %v", errExecute)
	}

	inputs := ojson.GetBytes(upstreamBody, "input").Array()
	if len(inputs) == 0 {
		t.Fatalf("upstream input missing: %s", upstreamBody)
	}
	foundCall := false
	foundResult := false
	for i, item := range inputs {
		for j, part := range item.Get("content").Array() {
			if part.Get("id").Exists() {
				t.Fatalf("input[%d].content[%d].id = %q, want omitted. Body: %s", i, j, part.Get("id").String(), upstreamBody)
			}
		}
		switch item.Get("type").String() {
		case "function_call":
			foundCall = true
			if got := item.Get("id").String(); got != "toolu_1" {
				t.Fatalf("function_call id = %q, want toolu_1. Body: %s", got, upstreamBody)
			}
			if item.Get("call_id").Exists() {
				t.Fatalf("function_call call_id must be omitted. Body: %s", upstreamBody)
			}
		case "function_result":
			foundResult = true
			if got := item.Get("call_id").String(); got != "toolu_1" {
				t.Fatalf("function_result call_id = %q, want toolu_1. Body: %s", got, upstreamBody)
			}
			if item.Get("id").Exists() {
				t.Fatalf("function_result id must be omitted. Body: %s", upstreamBody)
			}
		default:
			if item.Get("id").Exists() {
				t.Fatalf("input[%d].id = %q, want omitted. Body: %s", i, item.Get("id").String(), upstreamBody)
			}
		}
	}
	if !foundCall || !foundResult {
		t.Fatalf("missing function_call/function_result in upstream input: %s", upstreamBody)
	}
}

func TestGeminiExecutorNativeInteractionsStripsPassthroughInputIDsBeforeUpstream(t *testing.T) {
	payload := []byte(`{
		"model":"gemini-3.6-flash",
		"input":[
			{"type":"user_input","id":"msg_1","content":[{"type":"text","id":"txt_1","text":"hi"}]},
			{"type":"function_call","id":"toolu_1","call_id":"toolu_1","name":"lookup","arguments":{"q":"x"}},
			{"type":"function_result","id":"toolu_1","call_id":"toolu_1","result":"ok"}
		]
	}`)
	for _, stream := range []bool{false, true} {
		name := "execute"
		if stream {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			var upstreamBody []byte
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, errRead := io.ReadAll(r.Body)
				if errRead != nil {
					t.Fatalf("read request body: %v", errRead)
				}
				upstreamBody = append([]byte(nil), body...)
				if stream {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = w.Write([]byte("event: interaction.completed\ndata: {\"event_type\":\"interaction.completed\",\"interaction\":{\"id\":\"i1\",\"status\":\"completed\"}}\n\n"))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"interaction_1","object":"interaction","status":"completed","model":"gemini-3.6-flash","steps":[],"usage":{"total_input_tokens":1,"total_output_tokens":1}}`))
			}))
			defer server.Close()

			exec := NewGeminiInteractionsExecutor(&config.Config{})
			auth := &cliproxyauth.Auth{
				Provider: "gemini-interactions",
				Attributes: map[string]string{
					"api_key":  "test-key",
					"base_url": server.URL,
				},
			}
			req := cliproxyexecutor.Request{Model: "gemini-3.6-flash", Payload: payload}
			opts := cliproxyexecutor.Options{
				SourceFormat:   sdktranslator.FormatInteractions,
				ResponseFormat: sdktranslator.FormatInteractions,
			}
			if stream {
				result, errExecute := exec.ExecuteStream(context.Background(), auth, req, opts)
				if errExecute != nil {
					t.Fatalf("ExecuteStream() error = %v", errExecute)
				}
				for chunk := range result.Chunks {
					if chunk.Err != nil {
						t.Fatalf("stream chunk error: %v", chunk.Err)
					}
				}
			} else if _, errExecute := exec.Execute(context.Background(), auth, req, opts); errExecute != nil {
				t.Fatalf("Execute() error = %v", errExecute)
			}

			inputs := ojson.GetBytes(upstreamBody, "input").Array()
			if len(inputs) != 3 {
				t.Fatalf("upstream input count = %d, want 3. Body: %s", len(inputs), upstreamBody)
			}
			for i, item := range inputs {
				if item.Get("type").String() != "function_call" && item.Get("id").Exists() {
					t.Fatalf("input[%d].id = %q, want omitted. Body: %s", i, item.Get("id").String(), upstreamBody)
				}
				for j, part := range item.Get("content").Array() {
					if part.Get("id").Exists() {
						t.Fatalf("input[%d].content[%d].id = %q, want omitted. Body: %s", i, j, part.Get("id").String(), upstreamBody)
					}
				}
			}
			if got := ojson.GetBytes(upstreamBody, "input.0.content.0.text").String(); got != "hi" {
				t.Fatalf("user text = %q, want hi. Body: %s", got, upstreamBody)
			}
			if got := ojson.GetBytes(upstreamBody, "input.1.id").String(); got != "toolu_1" {
				t.Fatalf("function_call id = %q, want toolu_1. Body: %s", got, upstreamBody)
			}
			if ojson.GetBytes(upstreamBody, "input.1.call_id").Exists() {
				t.Fatalf("function_call call_id must be omitted. Body: %s", upstreamBody)
			}
			if got := ojson.GetBytes(upstreamBody, "input.2.call_id").String(); got != "toolu_1" {
				t.Fatalf("function_result call_id = %q, want toolu_1. Body: %s", got, upstreamBody)
			}
			if ojson.GetBytes(upstreamBody, "input.2.id").Exists() {
				t.Fatalf("function_result id must be omitted. Body: %s", upstreamBody)
			}
		})
	}
}

func TestGeminiExecutorNativeInteractionsAppliesThinkingSuffix(t *testing.T) {
	var upstreamBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Fatalf("read request body: %v", errRead)
		}
		upstreamBody = body
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"interaction_1","status":"completed","steps":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`))
	}))
	defer server.Close()

	exec := NewGeminiInteractionsExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		Provider: "gemini-interactions",
		Attributes: map[string]string{
			"api_key":  "test-key",
			"base_url": server.URL,
		},
	}
	req := cliproxyexecutor.Request{
		Model:   "gemini-3.1-flash-lite(high)",
		Payload: []byte(`{"model":"gemini-3.1-flash-lite(high)","generation_config":{"max_output_tokens":32},"input":"hi"}`),
	}
	_, errExecute := exec.Execute(context.Background(), auth, req, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatInteractions,
		ResponseFormat: sdktranslator.FormatInteractions,
	})
	if errExecute != nil {
		t.Fatalf("Execute() error = %v", errExecute)
	}
	if got := ojson.GetBytes(upstreamBody, "model").String(); got != "gemini-3.1-flash-lite" {
		t.Fatalf("model = %q, want gemini-3.1-flash-lite. Body: %s", got, string(upstreamBody))
	}
	if ojson.GetBytes(upstreamBody, "generationConfig").Exists() {
		t.Fatalf("generationConfig exists, want Interactions snake_case only. Body: %s", string(upstreamBody))
	}
	if ojson.GetBytes(upstreamBody, "generation_config.thinking_config").Exists() {
		t.Fatalf("thinking_config exists, want native Interactions fields. Body: %s", string(upstreamBody))
	}
	if got := ojson.GetBytes(upstreamBody, "generation_config.thinking_level").String(); got != "high" {
		t.Fatalf("thinking_level = %q, want high. Body: %s", got, string(upstreamBody))
	}
	if ojson.GetBytes(upstreamBody, "generation_config.thinking_summaries").Exists() {
		t.Fatalf("thinking_summaries should be absent without explicit summary intent. Body: %s", string(upstreamBody))
	}
}

func TestGeminiExecutorNativeInteractionsPreservesThinkingProtocolFields(t *testing.T) {
	var upstreamBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Fatalf("read request body: %v", errRead)
		}
		upstreamBody = body
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"interaction_1","status":"completed","steps":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`))
	}))
	defer server.Close()

	exec := NewGeminiInteractionsExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		Provider: "gemini-interactions",
		Attributes: map[string]string{
			"api_key":  "test-key",
			"base_url": server.URL,
		},
	}
	req := cliproxyexecutor.Request{
		Model:   "gemini-3.1-flash-lite",
		Payload: []byte(`{"model":"gemini-3.1-flash-lite","generation_config":{"tool_choice":"auto","thinking_level":"high","thinking_summaries":"auto"},"input":"hi"}`),
	}
	_, errExecute := exec.Execute(context.Background(), auth, req, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatInteractions,
		ResponseFormat: sdktranslator.FormatInteractions,
	})
	if errExecute != nil {
		t.Fatalf("Execute() error = %v", errExecute)
	}
	if ojson.GetBytes(upstreamBody, "generationConfig").Exists() {
		t.Fatalf("generationConfig exists, want Interactions snake_case only. Body: %s", string(upstreamBody))
	}
	if ojson.GetBytes(upstreamBody, "generation_config.thinking_config").Exists() {
		t.Fatalf("thinking_config exists, want native Interactions fields. Body: %s", string(upstreamBody))
	}
	if got := ojson.GetBytes(upstreamBody, "generation_config.thinking_level").String(); got != "high" {
		t.Fatalf("thinking_level = %q, want high. Body: %s", got, string(upstreamBody))
	}
	if got := ojson.GetBytes(upstreamBody, "generation_config.thinking_summaries").String(); got != "auto" {
		t.Fatalf("thinking_summaries = %q, want auto. Body: %s", got, string(upstreamBody))
	}
}

func TestGeminiExecutorNativeInteractionsPreservesApiRevision(t *testing.T) {
	var gotRevision string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotRevision = r.Header.Get("Api-Revision")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"interaction_1","status":"completed","steps":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`))
	}))
	defer server.Close()

	exec := NewGeminiInteractionsExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		Provider: "gemini-interactions",
		Attributes: map[string]string{
			"api_key":  "test-key",
			"base_url": server.URL,
		},
	}
	auth.Attributes["header:Api-Revision"] = "2026-06-01"
	req := cliproxyexecutor.Request{
		Model:   "agents/test-agent",
		Payload: []byte(`{"agent":"agents/test-agent","input":"hi"}`),
	}
	_, errExecute := exec.Execute(context.Background(), auth, req, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatInteractions,
		ResponseFormat: sdktranslator.FormatInteractions,
	})
	if errExecute != nil {
		t.Fatalf("Execute() error = %v", errExecute)
	}
	if gotRevision != "2026-06-01" {
		t.Fatalf("Api-Revision = %q, want 2026-06-01", gotRevision)
	}
}

func TestGeminiExecutorNativeInteractionsUsesRequestApiRevision(t *testing.T) {
	var gotRevision string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotRevision = r.Header.Get("Api-Revision")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"interaction_1","status":"completed","steps":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`))
	}))
	defer server.Close()

	exec := NewGeminiInteractionsExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		Provider: "gemini-interactions",
		Attributes: map[string]string{
			"api_key":  "test-key",
			"base_url": server.URL,
		},
	}
	req := cliproxyexecutor.Request{
		Model:   "agents/test-agent",
		Payload: []byte(`{"agent":"agents/test-agent","input":"hi"}`),
	}
	_, errExecute := exec.Execute(context.Background(), auth, req, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatInteractions,
		ResponseFormat: sdktranslator.FormatInteractions,
		Headers:        http.Header{"Api-Revision": []string{"2026-06-01"}},
	})
	if errExecute != nil {
		t.Fatalf("Execute() error = %v", errExecute)
	}
	if gotRevision != "2026-06-01" {
		t.Fatalf("Api-Revision = %q, want 2026-06-01", gotRevision)
	}
}

func TestGeminiExecutorNativeInteractionsRequestApiRevisionDoesNotOverrideAuthHeader(t *testing.T) {
	var gotRevision string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotRevision = r.Header.Get("Api-Revision")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"interaction_1","status":"completed","steps":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`))
	}))
	defer server.Close()

	exec := NewGeminiInteractionsExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{Attributes: map[string]string{
		"api_key":             "test-key",
		"base_url":            server.URL,
		"header:Api-Revision": "2026-06-01",
	}, Provider: "gemini-interactions"}
	req := cliproxyexecutor.Request{
		Model:   "agents/test-agent",
		Payload: []byte(`{"agent":"agents/test-agent","input":"hi"}`),
	}
	_, errExecute := exec.Execute(context.Background(), auth, req, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatInteractions,
		ResponseFormat: sdktranslator.FormatInteractions,
		Headers:        http.Header{"Api-Revision": []string{"2026-07-01"}},
	})
	if errExecute != nil {
		t.Fatalf("Execute() error = %v", errExecute)
	}
	if gotRevision != "2026-06-01" {
		t.Fatalf("Api-Revision = %q, want 2026-06-01", gotRevision)
	}
}

func TestGeminiExecutorNativeInteractionsStreamParsesUsage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("event: interaction.created\ndata: {\"event_type\":\"interaction.created\",\"interaction\":{\"id\":\"i1\"}}\n\n"))
		_, _ = w.Write([]byte("event: interaction.completed\ndata: {\"event_type\":\"interaction.completed\",\"interaction\":{\"id\":\"i1\",\"status\":\"completed\",\"usage\":{\"total_input_tokens\":2,\"total_output_tokens\":3,\"total_tokens\":5}}}\n\n"))
	}))
	defer server.Close()

	exec := NewGeminiInteractionsExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		Provider: "gemini-interactions",
		Attributes: map[string]string{
			"api_key":  "test-key",
			"base_url": server.URL,
		},
	}
	req := cliproxyexecutor.Request{
		Model:   "gemini-3.5-flash",
		Payload: []byte(`{"model":"gemini-3.5-flash","input":"hi","stream":true}`),
	}
	result, errExecute := exec.ExecuteStream(context.Background(), auth, req, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatInteractions,
		ResponseFormat: sdktranslator.FormatInteractions,
	})
	if errExecute != nil {
		t.Fatalf("ExecuteStream() error = %v", errExecute)
	}
	count := 0
	var completed []byte
	for chunk := range result.Chunks {
		count++
		if chunk.Err != nil {
			t.Fatalf("stream chunk error: %v", chunk.Err)
		}
		if !bytes.Contains(chunk.Payload, []byte("event:")) || !bytes.Contains(chunk.Payload, []byte("data:")) {
			t.Fatalf("chunk = %q, want complete SSE frame", string(chunk.Payload))
		}
		payload := geminiInteractionsSSEPayload(chunk.Payload)
		if ojson.GetBytes(payload, "event_type").String() == "interaction.completed" {
			completed = payload
		}
	}
	if count == 0 {
		t.Fatal("no stream chunks received")
	}
	if completed == nil {
		t.Fatal("interaction.completed chunk not found")
	}
	if got := ojson.GetBytes(completed, "interaction.usage.total_input_tokens").Int(); got != 2 {
		t.Fatalf("total_input_tokens = %d, want 2", got)
	}
	if got := ojson.GetBytes(completed, "interaction.usage.total_output_tokens").Int(); got != 3 {
		t.Fatalf("total_output_tokens = %d, want 3", got)
	}
	if got := ojson.GetBytes(completed, "interaction.usage.total_tokens").Int(); got != 5 {
		t.Fatalf("total_tokens = %d, want 5", got)
	}
}

func TestGeminiExecutorNativeInteractionsClaudeStreamPreservesToolSignature(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("event: interaction.created\ndata: {\"event_type\":\"interaction.created\",\"interaction\":{\"id\":\"i1\",\"model\":\"gemini-3.1-flash-lite\"}}\n\n"))
		_, _ = w.Write([]byte("event: step.start\ndata: {\"event_type\":\"step.start\",\"index\":0,\"step\":{\"type\":\"function_call\",\"id\":\"toolu_1\",\"signature\":\"sig_1\",\"name\":\"get_weather\",\"arguments\":{}}}\n\n"))
		_, _ = w.Write([]byte("event: step.delta\ndata: {\"event_type\":\"step.delta\",\"index\":0,\"delta\":{\"type\":\"arguments_delta\",\"arguments\":\"{\\\"location\\\":\\\"北京\\\"}\"}}\n\n"))
		_, _ = w.Write([]byte("event: step.stop\ndata: {\"event_type\":\"step.stop\",\"index\":0}\n\n"))
		_, _ = w.Write([]byte("event: interaction.completed\ndata: {\"event_type\":\"interaction.completed\",\"interaction\":{\"id\":\"i1\",\"status\":\"requires_action\",\"usage\":{\"total_input_tokens\":1,\"total_output_tokens\":2}}}\n\n"))
		_, _ = w.Write([]byte("event: done\ndata: [DONE]\n\n"))
	}))
	defer server.Close()

	exec := NewGeminiInteractionsExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		Provider: "gemini-interactions",
		Attributes: map[string]string{
			"api_key":  "test-key",
			"base_url": server.URL,
		},
	}
	req := cliproxyexecutor.Request{
		Model:   "gemini-3.1-flash-lite",
		Payload: []byte(`{"model":"gemini-3.1-flash-lite","stream":true,"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`),
	}

	result, errExecute := exec.ExecuteStream(context.Background(), auth, req, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatClaude,
		ResponseFormat: sdktranslator.FormatClaude,
	})
	if errExecute != nil {
		t.Fatalf("ExecuteStream() error = %v", errExecute)
	}

	var toolStart []byte
	var toolDelta []byte
	var messageStop []byte
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatalf("stream chunk error: %v", chunk.Err)
		}
		payload := geminiInteractionsSSEPayload(chunk.Payload)
		switch ojson.GetBytes(payload, "type").String() {
		case "content_block_start":
			if ojson.GetBytes(payload, "content_block.type").String() == "tool_use" {
				toolStart = payload
			}
		case "content_block_delta":
			if ojson.GetBytes(payload, "delta.type").String() == "input_json_delta" {
				toolDelta = payload
			}
		case "message_stop":
			messageStop = payload
		}
	}
	if toolStart == nil {
		t.Fatal("tool content_block_start chunk not found")
	}
	if got := ojson.GetBytes(toolStart, "content_block.signature").String(); got != "sig_1" {
		t.Fatalf("tool signature = %q, want sig_1. Payload: %s", got, string(toolStart))
	}
	if got := ojson.GetBytes(toolDelta, "delta.partial_json").String(); got != `{"location":"北京"}` {
		t.Fatalf("tool partial_json = %q, want location payload. Payload: %s", got, string(toolDelta))
	}
	if messageStop == nil {
		t.Fatal("message_stop chunk not found")
	}
}

func TestGeminiExecutorNativeInteractionsResponsesStreamEmitsDone(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("event: interaction.created\ndata: {\"event_type\":\"interaction.created\",\"interaction\":{\"id\":\"i1\",\"model\":\"gemini-3.1-flash-lite\"}}\n\n"))
		_, _ = w.Write([]byte("event: interaction.completed\ndata: {\"event_type\":\"interaction.completed\",\"interaction\":{\"id\":\"i1\",\"status\":\"completed\",\"usage\":{\"total_input_tokens\":1,\"total_output_tokens\":2}}}\n\n"))
		_, _ = w.Write([]byte("event: done\ndata: [DONE]\n\n"))
		_, _ = w.Write([]byte("event: done\ndata: [DONE]\n\n"))
		_, _ = w.Write([]byte("data: {\"event_type\":\"interaction.completed\",\"interaction\":{\"id\":\"late\"}}\n\n"))
	}))
	defer server.Close()

	exec := NewGeminiInteractionsExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		Provider: "gemini-interactions",
		Attributes: map[string]string{
			"api_key":  "test-key",
			"base_url": server.URL,
		},
	}
	req := cliproxyexecutor.Request{
		Model:   "gemini-3.1-flash-lite",
		Payload: []byte(`{"model":"gemini-3.1-flash-lite","stream":true,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`),
	}

	result, errExecute := exec.ExecuteStream(context.Background(), auth, req, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
	})
	if errExecute != nil {
		t.Fatalf("ExecuteStream() error = %v", errExecute)
	}

	done := 0
	completed := 0
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatalf("stream chunk error: %v", chunk.Err)
		}
		if bytes.Contains(chunk.Payload, []byte(`"type":"response.completed"`)) {
			completed++
		}
		if bytes.Contains(chunk.Payload, []byte(`"late"`)) {
			t.Fatal("post-terminal content was forwarded")
		}
		if bytes.Equal(bytes.TrimSpace(chunk.Payload), []byte("data: [DONE]")) {
			done++
		}
	}
	if done != 1 || completed != 1 {
		t.Fatalf("Responses terminal counts: DONE=%d completed=%d, want one each", done, completed)
	}
}

func TestGeminiExecutor_PrepareRequest_EmptyAPIKey_OmitsAuthHeaders(t *testing.T) {
	req, err := http.NewRequest(http.MethodPost, "https://custom-gemini.example.com/v1beta/models", nil)
	if err != nil {
		t.Fatalf("NewRequest() error = %v", err)
	}
	req.Header.Set("Authorization", "Bearer preexisting-bearer")
	req.Header.Set("x-goog-api-key", "preexisting-key")

	auth := &cliproxyauth.Auth{
		Provider: "gemini",
		Attributes: map[string]string{
			"auth_kind":           "apikey",
			"base_url":            "https://custom-gemini.example.com",
			"header:Custom-Token": "gemini-secret",
		},
	}
	exec := &GeminiExecutor{}
	if errPrep := exec.PrepareRequest(req, auth); errPrep != nil {
		t.Fatalf("PrepareRequest() error = %v", errPrep)
	}
	if got := req.Header.Get("Authorization"); got != "" {
		t.Fatalf("Authorization = %q, want empty", got)
	}
	if got := req.Header.Get("x-goog-api-key"); got != "" {
		t.Fatalf("x-goog-api-key = %q, want empty", got)
	}
	if got := req.Header.Get("Custom-Token"); got != "gemini-secret" {
		t.Fatalf("Custom-Token = %q, want gemini-secret", got)
	}
}

type malformedFunctionCallUsageCapture struct {
	authID  string
	records chan usage.Record
}

func (c *malformedFunctionCallUsageCapture) HandleUsage(_ context.Context, record usage.Record) {
	if c == nil || record.AuthID != c.authID {
		return
	}
	select {
	case c.records <- record:
	default:
	}
}

type malformedFunctionCallUsageNoop struct{}

func (malformedFunctionCallUsageNoop) HandleUsage(context.Context, usage.Record) {}

func assertMalformedFunctionCallFailedUsage(t *testing.T, records <-chan usage.Record) {
	t.Helper()
	var record usage.Record
	select {
	case record = <-records:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for usage record")
	}
	if !record.Failed {
		t.Fatalf("usage record Failed = false, want true; record=%+v", record)
	}
	if record.Detail.InputTokens != 120 || record.Detail.OutputTokens != 10 || record.Detail.ReasoningTokens != 313 || record.Detail.TotalTokens != 443 {
		t.Fatalf("usage detail = %+v, want Input=120 Output=10 Reasoning=313 Total=443", record.Detail)
	}
}

type malformedFunctionCallResultHook struct {
	cliproxyauth.NoopHook
	authID  string
	results chan cliproxyauth.Result
}

func (h *malformedFunctionCallResultHook) OnResult(_ context.Context, result cliproxyauth.Result) {
	if h == nil || result.AuthID != h.authID {
		return
	}
	select {
	case h.results <- result:
	default:
	}
}

func assertMalformedFunctionCallConductorResultUncooled(t *testing.T, manager *cliproxyauth.Manager, authID, model string, results <-chan cliproxyauth.Result) {
	t.Helper()
	var res cliproxyauth.Result
	select {
	case res = <-results:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for conductor result")
	}
	if res.Success || res.Error == nil {
		t.Fatalf("conductor result = %+v, want failure with error", res)
	}
	if res.Error.HTTPStatus != http.StatusBadGateway {
		t.Fatalf("conductor result HTTPStatus = %d, want 502; err=%+v", res.Error.HTTPStatus, res.Error)
	}
	if res.Error.Code != cliproxyauth.ErrorCodeTransientTransport {
		t.Fatalf("conductor result Code = %q, want %q", res.Error.Code, cliproxyauth.ErrorCodeTransientTransport)
	}
	updated, okAuth := manager.GetByID(authID)
	if !okAuth || updated == nil {
		t.Fatalf("expected auth %s to remain registered", authID)
	}
	if updated.Failed != 1 || updated.Success != 0 {
		t.Fatalf("auth counters = (Success=%d, Failed=%d), want (0, 1)", updated.Success, updated.Failed)
	}
	if updated.Unavailable || !updated.NextRetryAfter.IsZero() {
		t.Fatalf("zero-output 502 unexpectedly cooled auth: unavailable=%v next_retry_after=%v", updated.Unavailable, updated.NextRetryAfter)
	}
	if state := updated.ModelStates[model]; state != nil && (state.Unavailable || !state.NextRetryAfter.IsZero()) {
		t.Fatalf("zero-output 502 unexpectedly cooled model %s: %+v", model, state)
	}
}

func TestGeminiExecutorClaudeMalformedFunctionCallReturnsRetryableError(t *testing.T) {
	malformedBody := `{"candidates":[{"content":{"role":"model","parts":[]},"finishReason":"MALFORMED_FUNCTION_CALL"}],"usageMetadata":{"promptTokenCount":120,"candidatesTokenCount":10,"thoughtsTokenCount":313,"totalTokenCount":443},"modelVersion":"gemini-4-argon"}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, ":streamGenerateContent") {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: " + malformedBody + "\n\n"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(malformedBody))
	}))
	defer server.Close()

	exec := NewGeminiExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		ID:       t.Name(),
		Provider: "gemini",
		Attributes: map[string]string{
			"api_key":  "test-key",
			"base_url": server.URL,
		},
	}
	capture := &malformedFunctionCallUsageCapture{authID: auth.ID, records: make(chan usage.Record, 2)}
	usage.RegisterNamedPlugin(t.Name(), capture)
	t.Cleanup(func() {
		usage.RegisterNamedPlugin(t.Name(), malformedFunctionCallUsageNoop{})
	})

	req := cliproxyexecutor.Request{
		Model:   "gemini-4-argon",
		Payload: []byte(`{"model":"gemini-4-argon","max_tokens":1024,"messages":[{"role":"user","content":"hi"}]}`),
	}
	opts := cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatClaude,
		ResponseFormat: sdktranslator.FormatClaude,
	}

	_, errExec := exec.Execute(context.Background(), auth, req, opts)
	if errExec == nil {
		t.Fatal("Execute() error = nil, want retryable 502 error for MALFORMED_FUNCTION_CALL")
	}
	status, okStatus := errExec.(interface{ StatusCode() int })
	if !okStatus || status.StatusCode() != http.StatusBadGateway {
		t.Fatalf("Execute() error = %T %v, want status 502", errExec, errExec)
	}
	if got := ojson.Get(errExec.Error(), "error.type").String(); got != "api_error" {
		t.Fatalf("Execute() error.type = %q, want api_error. Error: %s", got, errExec.Error())
	}
	assertMalformedFunctionCallFailedUsage(t, capture.records)

	streamRes, errStream := exec.ExecuteStream(context.Background(), auth, req, opts)
	if errStream != nil {
		t.Fatalf("ExecuteStream() error = %v", errStream)
	}
	var combined bytes.Buffer
	var streamErr error
	for chunk := range streamRes.Chunks {
		if chunk.Err != nil {
			streamErr = chunk.Err
			continue
		}
		combined.Write(chunk.Payload)
	}
	if streamErr == nil {
		t.Fatal("ExecuteStream() chunk.Err = nil, want 502 error propagated for conductor/handler accounting")
	}
	streamStatus, okStreamStatus := streamErr.(interface{ StatusCode() int })
	if !okStreamStatus || streamStatus.StatusCode() != http.StatusBadGateway {
		t.Fatalf("ExecuteStream() chunk.Err = %T %v, want status 502", streamErr, streamErr)
	}
	streamText := combined.String()
	if strings.TrimSpace(streamText) != "" {
		t.Fatalf("stream unexpectedly emitted payload before bootstrap retryable error:\n%s", streamText)
	}
	if got := ojson.Get(streamErr.Error(), "error.type").String(); got != "api_error" {
		t.Fatalf("ExecuteStream() chunk.Err error.type = %q, want api_error; err=%s", got, streamErr.Error())
	}
	assertMalformedFunctionCallFailedUsage(t, capture.records)
}

func TestGeminiExecutorClaudeMalformedFunctionCallSplitUsageAndConductorFailure(t *testing.T) {
	finishChunk := `{"candidates":[{"content":{"role":"model","parts":[]},"finishReason":"MALFORMED_FUNCTION_CALL"}],"modelVersion":"gemini-4-argon"}`
	usageChunk := `{"usageMetadata":{"promptTokenCount":120,"candidatesTokenCount":10,"thoughtsTokenCount":313,"totalTokenCount":443},"modelVersion":"gemini-4-argon"}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: " + finishChunk + "\n\ndata: " + usageChunk + "\n\n"))
	}))
	defer server.Close()

	exec := NewGeminiExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		ID:       t.Name(),
		Provider: "gemini",
		Status:   cliproxyauth.StatusActive,
		Attributes: map[string]string{
			"api_key":  "test-key",
			"base_url": server.URL,
		},
	}
	capture := &malformedFunctionCallUsageCapture{authID: auth.ID, records: make(chan usage.Record, 1)}
	usage.RegisterNamedPlugin(t.Name(), capture)
	t.Cleanup(func() {
		usage.RegisterNamedPlugin(t.Name(), malformedFunctionCallUsageNoop{})
	})

	resultHook := &malformedFunctionCallResultHook{authID: auth.ID, results: make(chan cliproxyauth.Result, 1)}
	manager := cliproxyauth.NewManager(nil, nil, resultHook)
	manager.RegisterExecutor(exec)
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("Register() error = %v", errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: "gemini-4-argon"}})
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(auth.ID)
	})

	req := cliproxyexecutor.Request{
		Model:   "gemini-4-argon",
		Payload: []byte(`{"model":"gemini-4-argon","max_tokens":1024,"messages":[{"role":"user","content":"hi"}]}`),
	}
	opts := cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatClaude,
		ResponseFormat: sdktranslator.FormatClaude,
		Stream:         true,
	}

	streamRes, errStream := manager.ExecuteStream(context.Background(), []string{"gemini"}, req, opts)
	if errStream != nil {
		t.Fatalf("manager.ExecuteStream() error = %v", errStream)
	}
	var sawChunkErr bool
	for chunk := range streamRes.Chunks {
		if chunk.Err != nil {
			sawChunkErr = true
		}
	}
	if !sawChunkErr {
		t.Fatal("expected manager.ExecuteStream to receive terminal chunk.Err")
	}
	assertMalformedFunctionCallFailedUsage(t, capture.records)
	assertMalformedFunctionCallConductorResultUncooled(t, manager, auth.ID, "gemini-4-argon", resultHook.results)
}

func TestGeminiExecutorClaudeMalformedFunctionCallCancelAfterErrorPreservesUsageAndConductorFailure(t *testing.T) {
	malformedBody := `{"candidates":[{"content":{"role":"model","parts":[]},"finishReason":"MALFORMED_FUNCTION_CALL"}],"usageMetadata":{"promptTokenCount":120,"candidatesTokenCount":10,"thoughtsTokenCount":313,"totalTokenCount":443},"modelVersion":"gemini-4-argon"}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: "+malformedBody+"\n\n")
		if flusher, okFlush := w.(http.Flusher); okFlush {
			flusher.Flush()
		}
		<-r.Context().Done()
	}))
	defer server.Close()

	exec := NewGeminiExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		ID:       t.Name(),
		Provider: "gemini",
		Status:   cliproxyauth.StatusActive,
		Attributes: map[string]string{
			"api_key":  "test-key",
			"base_url": server.URL,
		},
	}
	capture := &malformedFunctionCallUsageCapture{authID: auth.ID, records: make(chan usage.Record, 1)}
	usage.RegisterNamedPlugin(t.Name(), capture)
	t.Cleanup(func() {
		usage.RegisterNamedPlugin(t.Name(), malformedFunctionCallUsageNoop{})
	})

	resultHook := &malformedFunctionCallResultHook{authID: auth.ID, results: make(chan cliproxyauth.Result, 1)}
	manager := cliproxyauth.NewManager(nil, nil, resultHook)
	manager.RegisterExecutor(exec)
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("Register() error = %v", errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: "gemini-4-argon"}})
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(auth.ID)
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := cliproxyexecutor.Request{
		Model:   "gemini-4-argon",
		Payload: []byte(`{"model":"gemini-4-argon","max_tokens":1024,"messages":[{"role":"user","content":"hi"}]}`),
	}
	opts := cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatClaude,
		ResponseFormat: sdktranslator.FormatClaude,
		Stream:         true,
	}

	streamRes, errStream := manager.ExecuteStream(ctx, []string{"gemini"}, req, opts)
	if errStream != nil {
		t.Fatalf("manager.ExecuteStream() error = %v", errStream)
	}
	for chunk := range streamRes.Chunks {
		if strings.Contains(string(chunk.Payload), "event: error\n") {
			cancel()
		}
	}
	assertMalformedFunctionCallFailedUsage(t, capture.records)
	assertMalformedFunctionCallConductorResultUncooled(t, manager, auth.ID, "gemini-4-argon", resultHook.results)
}

func TestGeminiExecutorPromptFeedbackBlockWithoutCandidatesReturnsError(t *testing.T) {
	cases := []struct {
		name           string
		upstreamBody   string
		format         sdktranslator.Format
		requestPayload []byte
		wantErrSubstr  string
	}{
		{
			name:           "openai_with_message",
			upstreamBody:   `{"promptFeedback":{"blockReason":"SAFETY","blockReasonMessage":"The prompt is blocked due to safety"},"usageMetadata":{"promptTokenCount":413751,"totalTokenCount":413751},"modelVersion":"gemini-4-argon"}`,
			format:         sdktranslator.FormatOpenAI,
			requestPayload: []byte(`{"model":"gemini-4-argon","messages":[{"role":"user","content":"hi"}]}`),
			wantErrSubstr:  "upstream blocked the prompt: SAFETY - The prompt is blocked due to safety",
		},
		{
			name:           "claude_empty_candidates_without_message",
			upstreamBody:   `{"candidates":[],"promptFeedback":{"blockReason":"PROHIBITED_CONTENT"},"usageMetadata":{"promptTokenCount":413751,"totalTokenCount":413751},"modelVersion":"gemini-4-argon"}`,
			format:         sdktranslator.FormatClaude,
			requestPayload: []byte(`{"model":"gemini-4-argon","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`),
			wantErrSubstr:  "upstream blocked the prompt: PROHIBITED_CONTENT",
		},
		{
			name:           "openai_responses_without_message",
			upstreamBody:   `{"promptFeedback":{"blockReason":"SAFETY"},"usageMetadata":{"promptTokenCount":413751,"totalTokenCount":413751},"modelVersion":"gemini-4-argon"}`,
			format:         sdktranslator.FormatOpenAIResponse,
			requestPayload: []byte(`{"model":"gemini-4-argon","input":"hi"}`),
			wantErrSubstr:  "upstream blocked the prompt: SAFETY",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(r.URL.Path, ":streamGenerateContent") {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = w.Write([]byte("data: " + tc.upstreamBody + "\n\n"))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.upstreamBody))
			}))
			defer server.Close()

			exec := NewGeminiExecutor(&config.Config{})
			auth := &cliproxyauth.Auth{
				ID:       t.Name(),
				Provider: "gemini",
				Attributes: map[string]string{
					"api_key":  "test-key",
					"base_url": server.URL,
				},
			}
			capture := &malformedFunctionCallUsageCapture{authID: auth.ID, records: make(chan usage.Record, 2)}
			usage.RegisterNamedPlugin(t.Name(), capture)
			t.Cleanup(func() {
				usage.RegisterNamedPlugin(t.Name(), malformedFunctionCallUsageNoop{})
			})

			req := cliproxyexecutor.Request{
				Model:   "gemini-4-argon",
				Payload: tc.requestPayload,
			}
			opts := cliproxyexecutor.Options{
				SourceFormat:   tc.format,
				ResponseFormat: tc.format,
			}

			_, errExec := exec.Execute(context.Background(), auth, req, opts)
			if errExec == nil {
				t.Fatal("Execute() error = nil, want 502 prompt block error")
			}
			status, okStatus := errExec.(interface{ StatusCode() int })
			if !okStatus || status.StatusCode() != http.StatusBadGateway {
				t.Fatalf("Execute() error = %T %v, want status 502", errExec, errExec)
			}
			if !strings.Contains(errExec.Error(), tc.wantErrSubstr) {
				t.Fatalf("Execute() error = %q, want %q", errExec.Error(), tc.wantErrSubstr)
			}

			streamRes, errStream := exec.ExecuteStream(context.Background(), auth, req, opts)
			if errStream != nil {
				t.Fatalf("ExecuteStream() error = %v", errStream)
			}
			var streamErr error
			for chunk := range streamRes.Chunks {
				if chunk.Err != nil {
					streamErr = chunk.Err
				}
			}
			if streamErr == nil {
				t.Fatal("ExecuteStream() chunk.Err = nil, want 502 prompt block error")
			}
			streamStatus, okStreamStatus := streamErr.(interface{ StatusCode() int })
			if !okStreamStatus || streamStatus.StatusCode() != http.StatusBadGateway {
				t.Fatalf("ExecuteStream() chunk.Err = %T %v, want status 502", streamErr, streamErr)
			}
			if !strings.Contains(streamErr.Error(), tc.wantErrSubstr) {
				t.Fatalf("ExecuteStream() chunk.Err = %q, want %q", streamErr.Error(), tc.wantErrSubstr)
			}

			for i := 0; i < 2; i++ {
				record := <-capture.records
				if !record.Failed || record.Detail.InputTokens != 413751 {
					t.Fatalf("usage record[%d] = %+v, want Failed=true InputTokens=413751", i, record)
				}
			}
		})
	}

	t.Run("candidates_with_promptFeedback_not_blocked", func(t *testing.T) {
		bodyWithCandidate := `{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],"promptFeedback":{"blockReason":"SAFETY"},"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":1,"totalTokenCount":11},"modelVersion":"gemini-4-argon"}`
		if msg, blocked := geminiPromptBlockErrorMessage([]byte(bodyWithCandidate)); blocked {
			t.Fatalf("geminiPromptBlockErrorMessage() = (%q, true), want empty false when candidates exist", msg)
		}
		wrappedBlocked := `{"response":{"promptFeedback":{"blockReason":"SAFETY","blockReasonMessage":"blocked"}}}`
		if msg, blocked := geminiPromptBlockErrorMessage([]byte(wrappedBlocked)); !blocked || msg != "upstream blocked the prompt: SAFETY - blocked" {
			t.Fatalf("geminiPromptBlockErrorMessage(wrapped) = (%q, %v), wantSAFETY blocked true", msg, blocked)
		}
	})

	t.Run("mid_stream_gemini_filter_block_returns_400_request_fault", func(t *testing.T) {
		thoughtFrame := `{"response":{"candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"thinking"}]}}],"usageMetadata":{"promptTokenCount":100,"thoughtsTokenCount":10,"totalTokenCount":110},"modelVersion":"gemini-4-argon-b","responseId":"resp-1"}}`
		filterFrame := `{"response":{"candidates":[{"content":{"parts":[{"text":"This request was blocked by Gemini's filters. They can occasionally trigger by mistake on safe coding, security, or biology-related queries. Please try rephrasing your prompt. You can [send feedback](https://ai.google.dev/gemini-api/docs/troubleshooting#file-bug) or read more about [our policies here](https://policies.google.com/terms/generative-ai/use-policy)."}]}}]}}`
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: " + thoughtFrame + "\n\ndata: " + filterFrame + "\n\n"))
		}))
		defer server.Close()

		exec := NewGeminiExecutor(&config.Config{})
		auth := &cliproxyauth.Auth{
			ID:       t.Name(),
			Provider: "gemini",
			Attributes: map[string]string{
				"api_key":  "test-key",
				"base_url": server.URL,
			},
		}
		req := cliproxyexecutor.Request{
			Model:   "gemini-4-argon-high",
			Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
		}
		opts := cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatGemini,
			ResponseFormat: sdktranslator.FormatGemini,
		}
		streamRes, errStream := exec.ExecuteStream(context.Background(), auth, req, opts)
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		var streamErr error
		for chunk := range streamRes.Chunks {
			if chunk.Err != nil {
				streamErr = chunk.Err
			}
		}
		if streamErr == nil {
			t.Fatal("ExecuteStream() chunk.Err = nil, want 400 filter block error")
		}
		streamStatus, okStatus := streamErr.(interface{ StatusCode() int })
		if !okStatus || streamStatus.StatusCode() != http.StatusBadRequest {
			t.Fatalf("ExecuteStream() chunk.Err = %T %v, want status 400", streamErr, streamErr)
		}
	})

	t.Run("mid_stream_quoted_filter_notice_followed_by_completion_succeeds", func(t *testing.T) {
		filterFrame := `{"response":{"candidates":[{"content":{"parts":[{"text":"This request was blocked by Gemini's filters. They can occasionally trigger by mistake on safe coding, security, or biology-related queries. Please try rephrasing your prompt. You can [send feedback](https://ai.google.dev/gemini-api/docs/troubleshooting#file-bug) or read more about [our policies here](https://policies.google.com/terms/generative-ai/use-policy)."}]}}]}}`
		finalFrame := `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":" (quoted above)"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":5,"totalTokenCount":17},"modelVersion":"gemini-4-argon-b","responseId":"resp-2"}}`
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: " + filterFrame + "\n\ndata: " + finalFrame + "\n\n"))
		}))
		defer server.Close()

		exec := NewGeminiExecutor(&config.Config{})
		auth := &cliproxyauth.Auth{
			ID:       t.Name(),
			Provider: "gemini",
			Attributes: map[string]string{
				"api_key":  "test-key",
				"base_url": server.URL,
			},
		}
		req := cliproxyexecutor.Request{
			Model:   "gemini-4-argon-high",
			Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"quote notice"}]}]}`),
		}
		opts := cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatGemini,
			ResponseFormat: sdktranslator.FormatGemini,
		}
		streamRes, errStream := exec.ExecuteStream(context.Background(), auth, req, opts)
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		var payloadCount int
		for chunk := range streamRes.Chunks {
			if chunk.Err != nil {
				t.Fatalf("unexpected stream error: %v", chunk.Err)
			}
			if len(chunk.Payload) > 0 {
				payloadCount++
			}
		}
		if payloadCount < 2 {
			t.Fatalf("expected both quoted chunk and completion chunk, got %d", payloadCount)
		}
	})
}

func TestGeminiAndVertexOpenAIStreamTruncationReturnsError(t *testing.T) {
	truncatedChunk := `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"partial"}]}}],"usageMetadata":{"promptTokenCount":20,"candidatesTokenCount":5,"totalTokenCount":25}}

`
	formats := []struct {
		name    string
		format  sdktranslator.Format
		payload []byte
	}{
		{
			name:    "openai_chat",
			format:  sdktranslator.FormatOpenAI,
			payload: []byte(`{"model":"gemini-2.5-flash","messages":[{"role":"user","content":"hi"}],"stream":true}`),
		},
	}
	for _, provider := range []string{"gemini", "vertex_api_key", "vertex_service_account"} {
		for _, fc := range formats {
			t.Run(provider+"/"+fc.name, func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/token" {
						w.Header().Set("Content-Type", "application/json")
						_, _ = io.WriteString(w, `{"access_token":"local-token","token_type":"Bearer","expires_in":3600}`)
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, truncatedChunk)
				}))
				defer server.Close()

				ctx, exec, auth := issue6258Executor(t, provider, server.URL)
				auth.ID = t.Name()
				capture := &malformedFunctionCallUsageCapture{authID: auth.ID, records: make(chan usage.Record, 1)}
				usage.RegisterNamedPlugin(t.Name(), capture)
				t.Cleanup(func() {
					usage.RegisterNamedPlugin(t.Name(), malformedFunctionCallUsageNoop{})
				})

				req := cliproxyexecutor.Request{
					Model:   "gemini-2.5-flash",
					Payload: fc.payload,
				}
				streamRes, errStream := exec.ExecuteStream(ctx, auth, req, cliproxyexecutor.Options{
					SourceFormat:   fc.format,
					ResponseFormat: fc.format,
					Stream:         true,
				})
				if errStream != nil {
					t.Fatalf("ExecuteStream() error = %v", errStream)
				}
				var streamErr error
				for chunk := range streamRes.Chunks {
					if chunk.Err != nil {
						streamErr = chunk.Err
					}
				}
				if streamErr == nil {
					t.Fatal("ExecuteStream() chunk.Err = nil, want 502 truncation error")
				}
				if !strings.Contains(streamErr.Error(), "upstream stream closed before finishReason") {
					t.Fatalf("ExecuteStream() chunk.Err = %q, want upstream stream closed before finishReason", streamErr.Error())
				}
				record := <-capture.records
				if !record.Failed || record.Detail.InputTokens != 20 {
					t.Fatalf("usage record = %+v, want Failed=true InputTokens=20", record)
				}
			})
		}
	}
}

func TestGeminiExecutorNativeInteractionsFromGeminiIssue7544(t *testing.T) {
	var upstreamBody []byte
	var gotRevision string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotRevision = r.Header.Get("Api-Revision")
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Fatalf("read request body: %v", errRead)
		}
		upstreamBody = body
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"interaction_7544","object":"interaction","status":"completed","steps":[{"type":"model_output","content":[{"type":"text","text":"ok"}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`))
	}))
	defer server.Close()

	exec := NewGeminiInteractionsExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		Provider: "gemini-interactions",
		Attributes: map[string]string{
			"api_key":  "test-key",
			"base_url": server.URL,
		},
	}
	req := cliproxyexecutor.Request{
		Model: "gemini-nano-banana-2.1",
		Payload: []byte(`{
			"contents":[{"role":"user","parts":[{"text":"Minimalist editorial weather card"}]}],
			"generationConfig":{
				"responseModalities":["IMAGE"],
				"imageConfig":{"aspectRatio":"16:9","imageSize":"1K"},
				"thinkingConfig":{"thinkingLevel":"high"}
			},
			"tools":[{"googleSearch":{"searchTypes":{"webSearch":{},"imageSearch":{}}}}]
		}`),
	}
	if _, errExecute := exec.Execute(context.Background(), auth, req, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatGemini,
		ResponseFormat: sdktranslator.FormatGemini,
	}); errExecute != nil {
		t.Fatalf("Execute() error = %v", errExecute)
	}

	if gotRevision != "2026-05-20" {
		t.Fatalf("Api-Revision = %q, want 2026-05-20", gotRevision)
	}
	if ojson.GetBytesNoCopy(upstreamBody, "generation_config.response_modalities").Exists() {
		t.Fatalf("generation_config.response_modalities must be omitted, body=%s", string(upstreamBody))
	}
	if ojson.GetBytesNoCopy(upstreamBody, "generation_config.image_config").Exists() {
		t.Fatalf("generation_config.image_config must be omitted, body=%s", string(upstreamBody))
	}
	if ojson.GetBytesNoCopy(upstreamBody, "generation_config.thinking_config").Exists() {
		t.Fatalf("generation_config.thinking_config must be omitted, body=%s", string(upstreamBody))
	}
	if got := ojson.GetBytesNoCopy(upstreamBody, "generation_config.thinking_level").String(); got != "high" {
		t.Fatalf("generation_config.thinking_level = %q, want high; body=%s", got, string(upstreamBody))
	}
	if got := ojson.GetBytesNoCopy(upstreamBody, "response_format.type").String(); got != "image" {
		t.Fatalf("response_format.type = %q, want image; body=%s", got, string(upstreamBody))
	}
	if got := ojson.GetBytesNoCopy(upstreamBody, "response_format.aspect_ratio").String(); got != "16:9" {
		t.Fatalf("response_format.aspect_ratio = %q, want 16:9; body=%s", got, string(upstreamBody))
	}
	if got := ojson.GetBytesNoCopy(upstreamBody, "response_format.image_size").String(); got != "1K" {
		t.Fatalf("response_format.image_size = %q, want 1K; body=%s", got, string(upstreamBody))
	}
	if ojson.GetBytesNoCopy(upstreamBody, "tools.0.google_search").Exists() {
		t.Fatalf("tools.0.google_search must be omitted, body=%s", string(upstreamBody))
	}
	if got := ojson.GetBytesNoCopy(upstreamBody, "tools.0.type").String(); got != "google_search" {
		t.Fatalf("tools.0.type = %q, want google_search; body=%s", got, string(upstreamBody))
	}
	searchTypes := ojson.GetBytesNoCopy(upstreamBody, "tools.0.search_types").Array()
	if len(searchTypes) != 2 || searchTypes[0].String() != "web_search" || searchTypes[1].String() != "image_search" {
		t.Fatalf("tools.0.search_types = %s, want [web_search, image_search]; body=%s", ojson.GetBytesNoCopy(upstreamBody, "tools.0.search_types").Raw, string(upstreamBody))
	}
}

func TestGeminiExecutorEmbeddingRequestStaysNative(t *testing.T) {
	type capture struct {
		path string
		body []byte
		auth string
	}
	var got capture
	var calls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Fatalf("read request body: %v", errRead)
		}
		got = capture{path: r.URL.String(), body: append([]byte(nil), body...), auth: r.Header.Get("x-goog-api-key")}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"embedding":{"values":[0.1,0.2]},"usageMetadata":{"promptTokenCount":3,"totalTokenCount":3}}`))
	}))
	defer server.Close()

	for _, tt := range []struct {
		name    string
		action  string
		payload string
		want    string
	}{
		{
			name:    "embedContent",
			action:  helps.GeminiEmbedContentAction,
			payload: `{"content":{"parts":[{"text":"hi"}]}}`,
			want:    `/v1beta/models/gemini-embedding-001:embedContent`,
		},
		{
			name:    "batchEmbedContents",
			action:  helps.GeminiBatchEmbedContentsAction,
			payload: `{"requests":[{"model":"models/gemini-embedding-001","content":{"parts":[{"text":"a"}]}},{"model":"models/gemini-embedding-001","content":{"parts":[{"text":"b"}]}}]}`,
			want:    `/v1beta/models/gemini-embedding-001:batchEmbedContents`,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got = capture{}
			calls = 0
			exec := NewGeminiExecutor(&config.Config{})
			auth := &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "test-key", "base_url": server.URL}}
			req := cliproxyexecutor.Request{
				Model:    "gemini-embedding-001",
				Payload:  []byte(tt.payload),
				Metadata: map[string]any{cliproxyexecutor.RequestActionMetadataKey: tt.action},
			}
			resp, err := exec.Execute(context.Background(), auth, req, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini})
			if err != nil {
				t.Fatalf("Execute() error = %v", err)
			}
			if calls != 1 {
				t.Fatalf("upstream calls = %d, want 1", calls)
			}
			if got.path != tt.want {
				t.Fatalf("upstream path = %q, want %q", got.path, tt.want)
			}
			if got.auth != "test-key" {
				t.Fatalf("x-goog-api-key = %q, want test-key", got.auth)
			}
			if strings.Contains(got.path, "alt=") {
				t.Fatalf("embedding request must not carry alt: %q", got.path)
			}
			for _, field := range []string{"contents", "safetySettings", "tools", "generationConfig"} {
				if ojson.GetBytes(got.body, field).Exists() {
					t.Fatalf("upstream body must not contain %q: %s", field, got.body)
				}
			}
			if string(resp.Payload) != `{"embedding":{"values":[0.1,0.2]},"usageMetadata":{"promptTokenCount":3,"totalTokenCount":3}}` {
				t.Fatalf("response payload = %s, want upstream body unchanged", resp.Payload)
			}
		})
	}
}

func TestGeminiExecutorEmbeddingIgnoresAltAndZeroOutput(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.String(), "alt=") {
			t.Errorf("embedding request must not carry alt: %q", r.URL.String())
		}
		w.Header().Set("Content-Type", "application/json")
		// No candidates and no usage metadata: still a valid embedding response.
		_, _ = w.Write([]byte(`{"embedding":{"values":[]}}`))
	}))
	defer server.Close()

	exec := NewGeminiExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "test-key", "base_url": server.URL}}
	req := cliproxyexecutor.Request{
		Model:    "gemini-embedding-001",
		Payload:  []byte(`{"content":{"parts":[{"text":"hi"}]}}`),
		Metadata: map[string]any{cliproxyexecutor.RequestActionMetadataKey: helps.GeminiEmbedContentAction},
	}
	resp, err := exec.Execute(context.Background(), auth, req, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, Alt: "sse"})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if string(resp.Payload) != `{"embedding":{"values":[]}}` {
		t.Fatalf("response payload = %s", resp.Payload)
	}
}

func TestGeminiExecutorEmbeddingMapsUpstreamError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"code":400,"message":"bad embedding input","status":"INVALID_ARGUMENT"}}`))
	}))
	defer server.Close()

	exec := NewGeminiExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "test-key", "base_url": server.URL}}
	req := cliproxyexecutor.Request{
		Model:    "gemini-embedding-001",
		Payload:  []byte(`{"content":{"parts":[{"text":"hi"}]}}`),
		Metadata: map[string]any{cliproxyexecutor.RequestActionMetadataKey: helps.GeminiEmbedContentAction},
	}
	_, err := exec.Execute(context.Background(), auth, req, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini})
	if err == nil {
		t.Fatal("Execute() error = nil, want upstream error")
	}
	var status interface{ StatusCode() int }
	if !errors.As(err, &status) || status.StatusCode() != http.StatusBadRequest {
		t.Fatalf("error = %v, want status %d", err, http.StatusBadRequest)
	}
}

func TestGeminiExecutorEmbeddingRejectsInvalidPayloadWithoutUpstream(t *testing.T) {
	var calls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	exec := NewGeminiExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "test-key", "base_url": server.URL}}
	req := cliproxyexecutor.Request{
		Model:    "gemini-embedding-001",
		Payload:  []byte(`[]`),
		Metadata: map[string]any{cliproxyexecutor.RequestActionMetadataKey: helps.GeminiEmbedContentAction},
	}
	_, err := exec.Execute(context.Background(), auth, req, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini})
	if err == nil {
		t.Fatal("Execute() error = nil, want client error")
	}
	var status interface{ StatusCode() int }
	if !errors.As(err, &status) || status.StatusCode() != http.StatusBadRequest {
		t.Fatalf("error = %v, want status %d", err, http.StatusBadRequest)
	}
	if calls != 0 {
		t.Fatalf("upstream calls = %d, want 0", calls)
	}
}

func TestGeminiInteractionsExecutorStillEmbedsNatively(t *testing.T) {
	var path string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"embedding":{"values":[1]}}`))
	}))
	defer server.Close()

	exec := NewGeminiInteractionsExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "test-key", "base_url": server.URL}}
	req := cliproxyexecutor.Request{
		Model:    "gemini-embedding-001",
		Payload:  []byte(`{"content":{"parts":[{"text":"hi"}]}}`),
		Metadata: map[string]any{cliproxyexecutor.RequestActionMetadataKey: helps.GeminiEmbedContentAction},
	}
	if _, err := exec.Execute(context.Background(), auth, req, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini}); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if path != "/v1beta/models/gemini-embedding-001:embedContent" {
		t.Fatalf("path = %q, want native embedding endpoint", path)
	}
}

func TestGeminiExecutorDecisionsRequestStaysNative(t *testing.T) {
	const upstreamBody = `{"answers":{"is_damaged":{"type":"noul","noul":0.99,"confidence":0.99}},"usage":{"total_input_tokens":100,"total_output_tokens":0,"total_tokens":100}}`
	var gotPath, gotQuery, gotKey string
	var gotBody []byte
	var calls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		body, _ := io.ReadAll(r.Body)
		gotPath, gotQuery, gotKey, gotBody = r.URL.Path, r.URL.RawQuery, r.Header.Get("x-goog-api-key"), append([]byte(nil), body...)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, upstreamBody)
	}))
	defer server.Close()

	exec := NewGeminiExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "test-key", "base_url": server.URL}}
	req := cliproxyexecutor.Request{
		Model:    "gemini-decision-1",
		Payload:  []byte(`{"input":"hi","questions":{"is_damaged":{"type":"noul","instructions":"damaged?"}}}`),
		Metadata: map[string]any{cliproxyexecutor.RequestActionMetadataKey: helps.GeminiDecisionsAction},
	}
	resp, err := exec.Execute(context.Background(), auth, req, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, Alt: "sse"})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if calls != 1 {
		t.Fatalf("upstream calls = %d, want 1", calls)
	}
	if gotPath != "/v1beta/decisions" {
		t.Fatalf("upstream path = %q, want model-less /v1beta/decisions", gotPath)
	}
	if gotQuery != "" {
		t.Fatalf("upstream query = %q, want empty (no alt)", gotQuery)
	}
	if gotKey != "test-key" {
		t.Fatalf("x-goog-api-key = %q, want test-key", gotKey)
	}
	if got := ojson.GetBytes(gotBody, "model").String(); got != "gemini-decision-1" {
		t.Fatalf("upstream model = %q, want bare gemini-decision-1", got)
	}
	for _, field := range []string{"contents", "safetySettings", "tools", "generationConfig"} {
		if ojson.GetBytes(gotBody, field).Exists() {
			t.Fatalf("upstream body must not contain %q: %s", field, gotBody)
		}
	}
	if string(resp.Payload) != upstreamBody {
		t.Fatalf("response payload = %s, want upstream body unchanged", resp.Payload)
	}
}

func TestGeminiExecutorDecisionsRejectsInvalidPayloadWithoutUpstream(t *testing.T) {
	var calls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	exec := NewGeminiExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "test-key", "base_url": server.URL}}
	for _, payload := range []string{`[]`, `{"input":"hi"}`, `{"input":"hi","questions":{},"stream":true}`} {
		req := cliproxyexecutor.Request{
			Model:    "gemini-decision-1",
			Payload:  []byte(payload),
			Metadata: map[string]any{cliproxyexecutor.RequestActionMetadataKey: helps.GeminiDecisionsAction},
		}
		_, err := exec.Execute(context.Background(), auth, req, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini})
		if err == nil {
			t.Fatalf("payload %s: Execute() error = nil, want client error", payload)
		}
		var status interface{ StatusCode() int }
		if !errors.As(err, &status) || status.StatusCode() != http.StatusBadRequest {
			t.Fatalf("payload %s: error = %v, want status %d", payload, err, http.StatusBadRequest)
		}
	}
	if calls != 0 {
		t.Fatalf("upstream calls = %d, want 0", calls)
	}
}

func TestGeminiExecutorDecisionsMapsUpstreamError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"code":429,"message":"quota","status":"RESOURCE_EXHAUSTED"}}`)
	}))
	defer server.Close()

	exec := NewGeminiExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "test-key", "base_url": server.URL}}
	req := cliproxyexecutor.Request{
		Model:    "gemini-decision-1",
		Payload:  []byte(`{"input":"hi","questions":{"q":{"type":"noul","instructions":"ok?"}}}`),
		Metadata: map[string]any{cliproxyexecutor.RequestActionMetadataKey: helps.GeminiDecisionsAction},
	}
	_, err := exec.Execute(context.Background(), auth, req, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini})
	if err == nil {
		t.Fatal("Execute() error = nil, want upstream error")
	}
	var status interface{ StatusCode() int }
	if !errors.As(err, &status) || status.StatusCode() != http.StatusTooManyRequests {
		t.Fatalf("error = %v, want status %d", err, http.StatusTooManyRequests)
	}
}

func TestGeminiInteractionsExecutorRoutesDecisionsNatively(t *testing.T) {
	var path string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"answers":{},"usage":{"total_input_tokens":1,"total_output_tokens":0,"total_tokens":1}}`)
	}))
	defer server.Close()

	exec := NewGeminiInteractionsExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{Provider: "gemini-interactions", Attributes: map[string]string{"api_key": "test-key", "base_url": server.URL}}
	req := cliproxyexecutor.Request{
		Model:    "gemini-decision-1",
		Payload:  []byte(`{"input":"hi","questions":{"q":{"type":"noul","instructions":"ok?"}}}`),
		Metadata: map[string]any{cliproxyexecutor.RequestActionMetadataKey: helps.GeminiDecisionsAction},
	}
	if _, err := exec.Execute(context.Background(), auth, req, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini}); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if path != "/v1beta/decisions" {
		t.Fatalf("path = %q, want native decisions endpoint (interactions must not hijack)", path)
	}
}

func TestGeminiExecutorCountTokensAcceptsSingleFunctionResponseFragment(t *testing.T) {
	var upstreamPath string
	var upstreamBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamPath = r.URL.Path
		body, _ := io.ReadAll(r.Body)
		upstreamBody = body
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"totalTokens":42}`))
	}))
	defer srv.Close()

	exec := NewGeminiExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		ID:       "gemini-count-tokens-fragment",
		Provider: "gemini",
		Attributes: map[string]string{
			"api_key":  "test-key",
			"base_url": srv.URL,
		},
	}
	payload := []byte(`{"contents":[{"role":"user","parts":[{"functionResponse":{"name":"read_file","id":"read_file__call_1","response":{"result":"ok"}}},{"inlineData":{"mimeType":"image/png","data":"AA=="}}]}]}`)
	resp, err := exec.CountTokens(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "gemini-4-neon",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatGemini,
		ResponseFormat: sdktranslator.FormatGemini,
	})
	if err != nil {
		t.Fatalf("CountTokens() error = %v", err)
	}
	if !strings.HasSuffix(upstreamPath, "/models/gemini-4-neon:countTokens") {
		t.Fatalf("upstream path = %q, want suffix /models/gemini-4-neon:countTokens", upstreamPath)
	}
	if got := ojson.GetBytesNoCopy(upstreamBody, "contents.0.parts.0.functionResponse.id").String(); got != "read_file__call_1" {
		t.Fatalf("upstream functionResponse.id = %q, want read_file__call_1; body=%s", got, upstreamBody)
	}
	if got := ojson.GetBytesNoCopy(resp.Payload, "totalTokens").Int(); got != 42 {
		t.Fatalf("totalTokens = %d, want 42; payload=%s", got, resp.Payload)
	}
}

// TestGeminiExecutorNativeKeepsStatusWhenErrorBodyTruncated guards the native
// embedding/Decisions paths against losing a 429 status and its Retry-After hint
// when the upstream truncates the error body: a transport-level read error must not
// mask the HTTP contract that drives credential cooldown.
func TestGeminiExecutorNativeKeepsStatusWhenErrorBodyTruncated(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			t.Error("upstream response writer does not support hijacking")
			return
		}
		conn, buf, errHijack := hijacker.Hijack()
		if errHijack != nil {
			t.Errorf("hijack upstream connection: %v", errHijack)
			return
		}
		defer func() {
			if errClose := conn.Close(); errClose != nil {
				t.Errorf("close hijacked connection: %v", errClose)
			}
		}()
		// Declare more body bytes than are written, then close: the client's body
		// read fails with an unexpected EOF after the status line was received.
		_, _ = buf.WriteString("HTTP/1.1 429 Too Many Requests\r\nContent-Type: application/json\r\nRetry-After: 7\r\nContent-Length: 160\r\n\r\n{\"error\":{\"code\":429")
		if errFlush := buf.Flush(); errFlush != nil {
			t.Errorf("flush hijacked response: %v", errFlush)
		}
	}))
	defer upstream.Close()

	for _, tt := range []struct {
		name    string
		action  string
		model   string
		payload string
	}{
		{
			name:    "embeddings",
			action:  helps.GeminiEmbedContentAction,
			model:   "gemini-embedding-001",
			payload: `{"content":{"parts":[{"text":"hi"}]}}`,
		},
		{
			name:    "decisions",
			action:  helps.GeminiDecisionsAction,
			model:   "gemini-decision-1",
			payload: `{"input":"hi","questions":{"q":{"type":"noul","instructions":"ok?"}}}`,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			exec := NewGeminiExecutor(&config.Config{})
			auth := &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "test-key", "base_url": upstream.URL}}
			req := cliproxyexecutor.Request{
				Model:    tt.model,
				Payload:  []byte(tt.payload),
				Metadata: map[string]any{cliproxyexecutor.RequestActionMetadataKey: tt.action},
			}
			_, err := exec.Execute(context.Background(), auth, req, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini})
			if err == nil {
				t.Fatal("Execute() error = nil, want upstream 429 error")
			}
			type statusCoder interface {
				StatusCode() int
				RetryAfter() *time.Duration
			}
			status, okStatus := err.(statusCoder)
			if !okStatus {
				t.Fatalf("error = %T %v, want status error", err, err)
			}
			if status.StatusCode() != http.StatusTooManyRequests {
				t.Fatalf("status code = %d, want %d", status.StatusCode(), http.StatusTooManyRequests)
			}
			delay := status.RetryAfter()
			if delay == nil || *delay != 7*time.Second {
				t.Fatalf("retry after = %v, want 7s from the Retry-After header", delay)
			}
		})
	}
}

// TestGeminiInteractionsExecutorRequestToFormatResolvesNativeActionsAsGemini guards
// the interceptor contract for native actions: they carry native Gemini JSON, so
// after-auth interceptors must not receive the interactions format.
func TestGeminiInteractionsExecutorRequestToFormatResolvesNativeActionsAsGemini(t *testing.T) {
	exec := NewGeminiInteractionsExecutor(&config.Config{})
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini}

	for _, tt := range []struct {
		name string
		req  cliproxyexecutor.Request
		want sdktranslator.Format
	}{
		{
			name: "embedding action",
			req: cliproxyexecutor.Request{
				Model:    "gemini-embedding-001",
				Payload:  []byte(`{"content":{"parts":[{"text":"hi"}]}}`),
				Metadata: map[string]any{cliproxyexecutor.RequestActionMetadataKey: helps.GeminiEmbedContentAction},
			},
			want: sdktranslator.FormatGemini,
		},
		{
			name: "decisions action",
			req: cliproxyexecutor.Request{
				Model:    "gemini-decision-1",
				Payload:  []byte(`{"input":"hi","questions":{}}`),
				Metadata: map[string]any{cliproxyexecutor.RequestActionMetadataKey: helps.GeminiDecisionsAction},
			},
			want: sdktranslator.FormatGemini,
		},
		{
			name: "chat request keeps interactions",
			req: cliproxyexecutor.Request{
				Model:   "gemini-2.5-pro",
				Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
			},
			want: sdktranslator.FormatInteractions,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := exec.RequestToFormat(tt.req, opts); got != tt.want {
				t.Fatalf("RequestToFormat() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestGeminiExecutorNativeInteractionsToolSchemasAndPayloadOrder_Issue9166(t *testing.T) {
	var upstreamBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		upstreamBody = body
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"inter_1","status":"completed","model":"gemini-3.8-flash","outputs":[{"type":"text","text":"ok"}]}`))
	}))
	defer srv.Close()

	cfg := &config.Config{
		Payload: config.PayloadConfig{
			Override: []config.PayloadRule{
				{
					Models: []config.PayloadModelRule{{Name: "gemini-3.8-flash", Protocol: "interactions"}},
					Params: map[string]any{
						"tools.0.parameters.description": "payload-override-wins",
						"tools.0.parameters.$ref":        "#/$defs/PayloadForced",
					},
				},
			},
		},
	}
	exec := NewGeminiInteractionsExecutor(cfg)
	auth := &cliproxyauth.Auth{
		ID:       "gemini-interactions-schema-auth",
		Provider: "gemini-interactions",
		Attributes: map[string]string{
			"api_key":  "test-key",
			"base_url": srv.URL,
		},
	}
	validSchema := `{"type":"object","properties":{"item":{"$ref":"#/$defs/Item"}},"$defs":{"Item":{"type":"string"}}}`
	payload := []byte(`{"model":"gemini-3.8-flash","input":"hi","tools":[{"type":"function","name":"mcp__codex_app__automation_update","parameters":{"type":"object","properties":{},"oneOf":[{"$ref":"#/$defs/__schema0"}],"$defs":{}}},{"type":"function","name":"valid_ref","parameters":` + validSchema + `}]}`)

	_, err := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "gemini-3.8-flash",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatInteractions,
		ResponseFormat: sdktranslator.FormatInteractions,
	})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	brokenParams := ojson.GetBytesNoCopy(upstreamBody, "tools.0.parameters")
	if brokenParams.Get("oneOf").Exists() || brokenParams.Get("$defs").Exists() {
		t.Fatalf("dangling $ref not sanitized before send: %s", brokenParams.Raw)
	}
	if got := brokenParams.Get("description").String(); got != "payload-override-wins" {
		t.Fatalf("payload override did not remain final semantic barrier: description=%q, params=%s", got, brokenParams.Raw)
	}
	if got := brokenParams.Get("$ref").String(); got != "#/$defs/PayloadForced" {
		t.Fatalf("payload override $ref was stripped after payload config: $ref=%q, params=%s", got, brokenParams.Raw)
	}
	if got := ojson.GetBytesNoCopy(upstreamBody, "tools.1.parameters").Raw; got != validSchema {
		t.Fatalf("valid $ref/$defs schema mutated:\ngot:  %s\nwant: %s", got, validSchema)
	}
}

func TestGeminiInteractionsExecutor_GeminiIDLessToolCallsEmitOfficialPairedIDs(t *testing.T) {
	var upstreamBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Errorf("read request body: %v", errRead)
		}
		upstreamBody = body
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"inter_1","status":"completed","steps":[{"type":"model_output","content":[{"type":"text","text":"done"}]}],"usage":{"total_input_tokens":1,"total_output_tokens":1,"total_tokens":2}}`))
	}))
	defer srv.Close()

	exec := NewGeminiInteractionsExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		ID:       "gemini-interactions-idless-tools-auth",
		Provider: "gemini-interactions",
		Attributes: map[string]string{
			"api_key":  "test-key",
			"base_url": srv.URL,
		},
	}
	payload := []byte(`{
		"contents": [
			{"role": "user", "parts": [{"text": "check weather and time"}]},
			{"role": "model", "parts": [
				{"functionCall": {"name": "lookup", "args": {"q": "a"}}},
				{"functionCall": {"name": "lookup", "args": {"q": "b"}}}
			]},
			{"role": "user", "parts": [
				{"functionResponse": {"name": "lookup", "response": {"val": 1}}},
				{"functionResponse": {"name": "lookup", "response": {"val": 2}}}
			]}
		]
	}`)

	if _, errExecute := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "gemini-3.5-flash",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatGemini,
		ResponseFormat: sdktranslator.FormatGemini,
	}); errExecute != nil {
		t.Fatalf("Execute() error = %v", errExecute)
	}

	steps := ojson.GetBytesNoCopy(upstreamBody, "input").Array()
	if len(steps) != 5 {
		t.Fatalf("input len = %d, want 5; body=%s", len(steps), string(upstreamBody))
	}
	if steps[1].Get("type").String() != "function_call" || steps[1].Get("id").String() != "call_1" || steps[1].Get("call_id").Exists() {
		t.Fatalf("steps[1] = %s, want function_call id=call_1 without call_id", steps[1].Raw)
	}
	if steps[2].Get("type").String() != "function_call" || steps[2].Get("id").String() != "call_2" || steps[2].Get("call_id").Exists() {
		t.Fatalf("steps[2] = %s, want function_call id=call_2 without call_id", steps[2].Raw)
	}
	if steps[3].Get("type").String() != "function_result" || steps[3].Get("call_id").String() != "call_1" || steps[3].Get("id").Exists() {
		t.Fatalf("steps[3] = %s, want function_result call_id=call_1 without id", steps[3].Raw)
	}
	if steps[4].Get("type").String() != "function_result" || steps[4].Get("call_id").String() != "call_2" || steps[4].Get("id").Exists() {
		t.Fatalf("steps[4] = %s, want function_result call_id=call_2 without id", steps[4].Raw)
	}
}
