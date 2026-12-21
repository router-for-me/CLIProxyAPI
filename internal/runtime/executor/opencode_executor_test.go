package executor

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	opencodeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/opencode"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func openCodeTestAuth(t *testing.T, rawCatalog string) *cliproxyauth.Auth {
	t.Helper()
	catalog, err := opencodeauth.ParseCatalog([]byte(rawCatalog), time.Now())
	if err != nil {
		t.Fatalf("ParseCatalog() error = %v", err)
	}
	expiry := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	auth := &cliproxyauth.Auth{
		ID:       "opencode-test-auth",
		Provider: opencodeauth.ProviderID,
		Status:   cliproxyauth.StatusActive,
		Metadata: map[string]any{
			"type":          opencodeauth.ProviderID,
			"auth_kind":     "oauth",
			"access_token":  "opencode-access",
			"refresh_token": "opencode-refresh",
			"org_id":        "org-1",
			"org_name":      "Alpha",
			"server":        "https://opencode.ai/console",
			"user_id":       "user-1",
			"email":         "user@example.com",
			"expired":       expiry,
		},
		Attributes: map[string]string{
			"auth_kind": "oauth",
			"server":    "https://opencode.ai/console",
			"org_id":    "org-1",
		},
		Storage: &opencodeauth.TokenStorage{
			Type:         opencodeauth.ProviderID,
			AuthKind:     "oauth",
			AccessToken:  "opencode-access",
			RefreshToken: "opencode-refresh",
			OrgID:        "org-1",
			Server:       "https://opencode.ai/console",
			Expired:      expiry,
		},
	}
	auth.OpenCodeCatalog = catalog
	return auth
}

const openCodeProtocolCatalog = `{
	"providers": {
		"opencode": {
			"package": "@ai-sdk/openai-compatible",
			"settings": {"baseURL": "https://zen.example/zen/v1"},
			"models": {
				"chat": {"name": "Chat", "wire_api": "openai"},
				"resp": {"name": "Responses", "wire_api": "openai-response"},
				"claude": {"name": "Claude", "wire_api": "claude"},
				"gemini": {"name": "Gemini", "wire_api": "gemini"}
			}
		},
		"opencode-go": {
			"package": "@ai-sdk/openai-compatible",
			"settings": {"baseURL": "https://go.example/inference/go/v1"},
			"models": {
				"kimi-k2.5": {"name": "Kimi Go"}
			}
		}
	}
}`

func TestOpenCodeExecutorWireProtocolMatrix(t *testing.T) {
	executor := NewOpenCodeExecutor(&config.Config{})
	auth := openCodeTestAuth(t, openCodeProtocolCatalog)
	type protocol struct {
		model   string
		format  sdktranslator.Format
		path    string
		reqBody string
		resp    string
		sse     string
	}
	protocols := []protocol{
		{
			model: "chat", format: sdktranslator.FormatOpenAI, path: "/zen/v1/chat/completions",
			reqBody: `{"messages":[{"role":"user","content":"hello"}]}`,
			resp:    `{"id":"chat-1","object":"chat.completion","created":1,"model":"chat","choices":[{"index":0,"message":{"role":"assistant","content":"success"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}`,
			sse:     "data: {\"id\":\"chat-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"chat\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"success\"},\"finish_reason\":null}]}\n\ndata: {\"id\":\"chat-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"chat\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n",
		},
		{
			model: "resp", format: sdktranslator.FormatOpenAIResponse, path: "/zen/v1/responses",
			reqBody: `{"input":"hello"}`,
			resp:    `{"id":"resp_1","object":"response","created_at":1,"model":"resp","status":"completed","output":[{"id":"msg_1","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"success","annotations":[]}]}],"usage":{"input_tokens":3,"output_tokens":1,"total_tokens":4}}`,
			sse:     "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"model\":\"resp\",\"status\":\"in_progress\"}}\n\nevent: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"content_index\":0,\"delta\":\"success\"}\n\nevent: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"model\":\"resp\",\"status\":\"completed\",\"output\":[],\"usage\":{\"input_tokens\":3,\"output_tokens\":1,\"total_tokens\":4}}}\n\n",
		},
		{
			model: "claude", format: sdktranslator.FormatClaude, path: "/zen/v1/messages",
			reqBody: `{"max_tokens":128,"messages":[{"role":"user","content":"hello"}]}`,
			resp:    `{"id":"msg_1","type":"message","model":"claude","role":"assistant","content":[{"type":"text","text":"success"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":1}}`,
			sse:     "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"model\":\"claude\",\"role\":\"assistant\",\"content\":[],\"usage\":{\"input_tokens\":3}}}\n\nevent: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\nevent: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"success\"}}\n\nevent: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\nevent: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
		},
		{
			model: "gemini", format: sdktranslator.FormatGemini, path: "/zen/v1/models/gemini:generateContent",
			reqBody: `{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`,
			resp:    `{"candidates":[{"content":{"role":"model","parts":[{"text":"success"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":1,"totalTokenCount":4}}`,
			sse:     "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"success\"}]}}]}\n\ndata: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":3,\"candidatesTokenCount\":1,\"totalTokenCount\":4}}\n\n",
		},
	}
	sourceBodies := map[sdktranslator.Format]string{
		sdktranslator.FormatOpenAI:         `{"messages":[{"role":"user","content":"hello"}]}`,
		sdktranslator.FormatOpenAIResponse: `{"input":"hello"}`,
		sdktranslator.FormatClaude:         `{"max_tokens":128,"messages":[{"role":"user","content":"hello"}]}`,
		sdktranslator.FormatGemini:         `{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`,
	}
	sourceFormats := []sdktranslator.Format{sdktranslator.FormatOpenAI, sdktranslator.FormatOpenAIResponse, sdktranslator.FormatClaude, sdktranslator.FormatGemini}
	for _, target := range protocols {
		for _, from := range sourceFormats {
			for _, stream := range []bool{false, true} {
				name := target.format.String() + "/from-" + from.String()
				if stream {
					name += "/stream"
				} else {
					name += "/nonstream"
				}
				t.Run(name, func(t *testing.T) {
					requestBody := target.reqBody
					if from != target.format {
						requestBody = sourceBodies[from]
					}
					req := cliproxyexecutor.Request{Model: "opencode/" + target.model, Payload: []byte(requestBody)}
					opts := cliproxyexecutor.Options{SourceFormat: from, Stream: stream, Headers: http.Header{"x-opencode-session-id": {"ses-1"}, "x-session-affinity": {"aff-1"}}}
					planned, errPlan := executor.PlanRequestRoute(t.Context(), auth, req, opts, false)
					if errPlan != nil {
						t.Fatalf("PlanRequestRoute() error = %v", errPlan)
					}
					if got := executor.RequestToFormat(req, planned); got != target.format {
						t.Fatalf("RequestToFormat() = %q, want %q", got, target.format)
					}
					ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", roundTripFunc(func(r *http.Request) (*http.Response, error) {
						wantPath := target.path
						if stream && target.format == sdktranslator.FormatGemini {
							wantPath = strings.Replace(wantPath, ":generateContent", ":streamGenerateContent", 1)
						}
						if r.URL.Path != wantPath || r.URL.Host != "zen.example" {
							t.Fatalf("upstream URL = %s, want host zen.example path %q", r.URL, wantPath)
						}
						if stream && target.format == sdktranslator.FormatGemini && r.URL.Query().Get("alt") != "sse" {
							t.Fatalf("gemini stream query = %q", r.URL.RawQuery)
						}
						if r.Header.Get("x-opencode-org-id") != "org-1" || r.Header.Get("User-Agent") != opencodeauth.UserAgent {
							t.Fatalf("opencode headers = %v", r.Header)
						}
						if r.Header.Get("x-opencode-session-id") != "ses-1" || r.Header.Get("x-session-affinity") != "aff-1" {
							t.Fatalf("session affinity headers = %v", r.Header)
						}
						switch target.format {
						case sdktranslator.FormatClaude:
							if r.Header.Get("x-api-key") != "opencode-access" || r.Header.Get("anthropic-version") != "2023-06-01" || r.Header.Get("Authorization") != "" {
								t.Fatalf("claude headers = %v", r.Header)
							}
						case sdktranslator.FormatGemini:
							if r.Header.Get("x-goog-api-key") != "opencode-access" || r.Header.Get("Authorization") != "" {
								t.Fatalf("gemini headers = %v", r.Header)
							}
						default:
							if r.Header.Get("Authorization") != "Bearer opencode-access" || r.Header.Get("x-api-key") != "" {
								t.Fatalf("openai headers = %v", r.Header)
							}
						}
						body, _ := io.ReadAll(r.Body)
						if !bytes.Contains(body, []byte("hello")) {
							t.Fatalf("upstream body lost prompt: %s", body)
						}
						wire := target.resp
						if stream {
							wire = target.sse
						}
						return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(wire)), Request: r}, nil
					}))
					if stream {
						result, errStream := executor.ExecuteStream(ctx, auth, req, planned)
						if errStream != nil {
							t.Fatalf("ExecuteStream() error = %v", errStream)
						}
						var output bytes.Buffer
						for chunk := range result.Chunks {
							if chunk.Err != nil {
								t.Fatalf("stream chunk error = %v", chunk.Err)
							}
							output.Write(chunk.Payload)
						}
						if !bytes.Contains(output.Bytes(), []byte("success")) {
							t.Fatalf("stream output missing content: %s", output.String())
						}
						if from == target.format && (target.format == sdktranslator.FormatClaude || target.format == sdktranslator.FormatOpenAIResponse) && !bytes.Contains(output.Bytes(), []byte("event:")) {
							t.Fatalf("expected SSE event frames: %s", output.String())
						}
					} else {
						result, errExec := executor.Execute(ctx, auth, req, planned)
						if errExec != nil {
							t.Fatalf("Execute() error = %v", errExec)
						}
						if !bytes.Contains(result.Payload, []byte("success")) {
							t.Fatalf("response missing content: %s", result.Payload)
						}
					}
				})
			}
		}
	}
}

func TestOpenCodeExecutorGoNamespaceNeverReroutesToZen(t *testing.T) {
	executor := NewOpenCodeExecutor(&config.Config{})
	auth := openCodeTestAuth(t, openCodeProtocolCatalog)
	req := cliproxyexecutor.Request{Model: "opencode-go/kimi-k2.5", Payload: []byte(`{"messages":[{"role":"user","content":"hello"}]}`)}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI}
	planned, errPlan := executor.PlanRequestRoute(t.Context(), auth, req, opts, false)
	if errPlan != nil {
		t.Fatal(errPlan)
	}
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "go.example" || r.URL.Path != "/inference/go/v1/chat/completions" {
			t.Fatalf("Go request routed to %s", r.URL)
		}
		body, _ := io.ReadAll(r.Body)
		if !bytes.Contains(body, []byte(`"model":"kimi-k2.5"`)) {
			t.Fatalf("upstream body = %s", body)
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"id":"chat-1","object":"chat.completion","created":1,"model":"kimi-k2.5","choices":[{"index":0,"message":{"role":"assistant","content":"go-ok"},"finish_reason":"stop"}]}`)), Request: r}, nil
	}))
	result, errExec := executor.Execute(ctx, auth, req, planned)
	if errExec != nil {
		t.Fatal(errExec)
	}
	if !bytes.Contains(result.Payload, []byte("go-ok")) {
		t.Fatalf("response = %s", result.Payload)
	}
}

func TestOpenCodeExecutorPayloadBarrierIsFinalBeforeSerialization(t *testing.T) {
	cfg := &config.Config{Payload: config.PayloadConfig{Override: []config.PayloadRule{{
		Models: []config.PayloadModelRule{{Name: "opencode/claude", Protocol: "claude"}},
		Params: map[string]any{
			"max_tokens": 11,
			"stream":     false,
			"model":      "overridden-model",
		},
	}}}}
	executor := NewOpenCodeExecutor(cfg)
	auth := openCodeTestAuth(t, openCodeProtocolCatalog)
	req := cliproxyexecutor.Request{Model: "opencode/claude", Payload: []byte(`{"max_tokens":123,"messages":[{"role":"user","content":"hello"}],"stream":true}`)}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, Stream: true}
	planned, errPlan := executor.PlanRequestRoute(t.Context(), auth, req, opts, false)
	if errPlan != nil {
		t.Fatal(errPlan)
	}
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(r.Body)
		if !bytes.Contains(body, []byte(`"max_tokens":11`)) {
			t.Fatalf("payload override was overwritten: %s", body)
		}
		if !bytes.Contains(body, []byte(`"model":"overridden-model"`)) {
			t.Fatalf("payload model override was overwritten: %s", body)
		}
		if !bytes.Contains(body, []byte(`"stream":false`)) {
			t.Fatalf("payload stream override was overwritten: %s", body)
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"model\":\"claude\",\"role\":\"assistant\",\"content\":[],\"usage\":{\"input_tokens\":1}}}\n\nevent: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")), Request: r}, nil
	}))
	result, errStream := executor.ExecuteStream(ctx, auth, req, planned)
	if errStream != nil {
		t.Fatal(errStream)
	}
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatalf("chunk error = %v", chunk.Err)
		}
	}
}

func TestOpenCodeExecutor429RetryAfterAndFreeLimitGoActiveError(t *testing.T) {
	executor := NewOpenCodeExecutor(&config.Config{})
	auth := openCodeTestAuth(t, openCodeProtocolCatalog)
	req := cliproxyexecutor.Request{Model: "opencode-go/kimi-k2.5", Payload: []byte(`{"messages":[{"role":"user","content":"hello"}]}`)}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI}
	planned, errPlan := executor.PlanRequestRoute(t.Context(), auth, req, opts, false)
	if errPlan != nil {
		t.Fatal(errPlan)
	}
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", roundTripFunc(func(r *http.Request) (*http.Response, error) {
		header := make(http.Header)
		header.Set("Retry-After", "45")
		header.Set("Content-Type", "application/json")
		return &http.Response{StatusCode: http.StatusTooManyRequests, Header: header, Body: io.NopCloser(strings.NewReader(`{"error":{"type":"FreeLimitGoActiveError","message":"free limit active"}}`)), Request: r}, nil
	}))
	_, errExec := executor.Execute(ctx, auth, req, planned)
	if errExec == nil {
		t.Fatal("expected 429 error")
	}
	var statusErr statusErr
	if !errors.As(errExec, &statusErr) || statusErr.code != http.StatusTooManyRequests {
		t.Fatalf("error = %#v", errExec)
	}
	retryAfter := statusErr.RetryAfter()
	if retryAfter == nil || *retryAfter != 45*time.Second {
		t.Fatalf("retry after = %v, want 45s", retryAfter)
	}
}

func TestOpenCodeExecutorGeminiStreamDrainsTrailingUsageAfterFinishReason(t *testing.T) {
	executor := NewOpenCodeExecutor(&config.Config{})
	auth := openCodeTestAuth(t, openCodeProtocolCatalog)
	sse := "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"hel\"}]}}]}\n\n" +
		"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[]},\"finishReason\":\"STOP\"}]}\n\n" +
		"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[]}}],\"usageMetadata\":{\"promptTokenCount\":3,\"candidatesTokenCount\":2,\"totalTokenCount\":5}}\n\n"
	for _, from := range []sdktranslator.Format{sdktranslator.FormatOpenAI, sdktranslator.FormatClaude} {
		t.Run(from.String(), func(t *testing.T) {
			requestBody := `{"messages":[{"role":"user","content":"hello"}]}`
			if from == sdktranslator.FormatClaude {
				requestBody = `{"max_tokens":128,"messages":[{"role":"user","content":"hello"}]}`
			}
			req := cliproxyexecutor.Request{Model: "opencode/gemini", Payload: []byte(requestBody)}
			opts := cliproxyexecutor.Options{SourceFormat: from, Stream: true}
			planned, errPlan := executor.PlanRequestRoute(t.Context(), auth, req, opts, false)
			if errPlan != nil {
				t.Fatal(errPlan)
			}
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(sse)), Request: r}, nil
			}))
			result, errStream := executor.ExecuteStream(ctx, auth, req, planned)
			if errStream != nil {
				t.Fatal(errStream)
			}
			var output bytes.Buffer
			for chunk := range result.Chunks {
				if chunk.Err != nil {
					t.Fatalf("stream chunk error = %v", chunk.Err)
				}
				output.Write(chunk.Payload)
			}
			if !strings.Contains(output.String(), "hel") {
				t.Fatalf("stream output missing content: %s", output.String())
			}
			if from == sdktranslator.FormatOpenAI {
				if !strings.Contains(output.String(), `"total_tokens":5`) || !strings.Contains(output.String(), `"prompt_tokens":3`) {
					t.Fatalf("stream output dropped trailing usage: %s", output.String())
				}
			} else if !strings.Contains(output.String(), `"input_tokens":3`) || !strings.Contains(output.String(), `"output_tokens":2`) {
				t.Fatalf("stream output dropped trailing usage: %s", output.String())
			}
			if from == sdktranslator.FormatClaude && !strings.Contains(output.String(), "message_stop") {
				t.Fatalf("translated Claude stream missing terminal event: %s", output.String())
			}
		})
	}
}

func TestOpenCodeExecutorGeminiTruncatedStreamFails(t *testing.T) {
	executor := NewOpenCodeExecutor(&config.Config{})
	auth := openCodeTestAuth(t, openCodeProtocolCatalog)
	req := cliproxyexecutor.Request{Model: "opencode/gemini", Payload: []byte(`{"messages":[{"role":"user","content":"hello"}]}`)}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI, Stream: true}
	planned, errPlan := executor.PlanRequestRoute(t.Context(), auth, req, opts, false)
	if errPlan != nil {
		t.Fatal(errPlan)
	}
	sse := "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"partial\"}]}}]}\n\n"
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(sse)), Request: r}, nil
	}))
	result, errStream := executor.ExecuteStream(ctx, auth, req, planned)
	if errStream != nil {
		t.Fatal(errStream)
	}
	var streamErr error
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			streamErr = chunk.Err
		}
	}
	if streamErr == nil {
		t.Fatal("truncated Gemini stream was reported as successful")
	}
	var status statusErr
	if !errors.As(streamErr, &status) || status.code != http.StatusBadGateway {
		t.Fatalf("truncated stream error = %#v, want 502", streamErr)
	}
}

func TestOpenCodeExecutorThinkingSuffixes(t *testing.T) {
	executor := NewOpenCodeExecutor(&config.Config{})
	auth := openCodeTestAuth(t, openCodeProtocolCatalog)
	cases := []struct {
		name     string
		model    string
		from     sdktranslator.Format
		payload  string
		wantKey  string
		response string
	}{
		{
			name:     "OpenAI effort suffix",
			model:    "opencode/chat(high)",
			from:     sdktranslator.FormatOpenAI,
			payload:  `{"messages":[{"role":"user","content":"hello"}]}`,
			wantKey:  `"reasoning_effort":"high"`,
			response: `{"id":"x","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`,
		},
		{
			name:     "Claude effort suffix",
			model:    "opencode/claude(high)",
			from:     sdktranslator.FormatOpenAI,
			payload:  `{"messages":[{"role":"user","content":"hello"}]}`,
			wantKey:  `"effort":"high"`,
			response: `{"id":"msg_1","type":"message","model":"claude","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := cliproxyexecutor.Request{Model: tc.model, Payload: []byte(tc.payload)}
			opts := cliproxyexecutor.Options{SourceFormat: tc.from}
			planned, errPlan := executor.PlanRequestRoute(t.Context(), auth, req, opts, false)
			if errPlan != nil {
				t.Fatal(errPlan)
			}
			var captured []byte
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", roundTripFunc(func(r *http.Request) (*http.Response, error) {
				captured, _ = io.ReadAll(r.Body)
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(tc.response)), Request: r}, nil
			}))
			if _, errExec := executor.Execute(ctx, auth, req, planned); errExec != nil {
				t.Fatal(errExec)
			}
			if !strings.Contains(string(captured), tc.wantKey) {
				t.Fatalf("thinking suffix not applied to %s: %s", tc.model, captured)
			}
		})
	}
}

func TestOpenCodeExecutorCountTokensAcrossWireFormats(t *testing.T) {
	executor := NewOpenCodeExecutor(&config.Config{})
	auth := openCodeTestAuth(t, openCodeProtocolCatalog)
	for _, model := range []string{"opencode/chat", "opencode/resp", "opencode/claude", "opencode/gemini"} {
		t.Run(model, func(t *testing.T) {
			req := cliproxyexecutor.Request{Model: model, Payload: []byte(`{"messages":[{"role":"user","content":"hello world"}]}`)}
			opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI}
			planned, errPlan := executor.PlanRequestRoute(t.Context(), auth, req, opts, false)
			if errPlan != nil {
				t.Fatal(errPlan)
			}
			resp, errCount := executor.CountTokens(t.Context(), auth, req, planned)
			if errCount != nil {
				t.Fatalf("CountTokens() error = %v", errCount)
			}
			if len(resp.Payload) == 0 {
				t.Fatal("CountTokens() returned empty payload")
			}
			if !strings.Contains(string(resp.Payload), `"`) {
				t.Fatalf("CountTokens() payload = %s", resp.Payload)
			}
			if strings.Contains(string(resp.Payload), `"total_tokens":0`) || strings.Contains(string(resp.Payload), `"totalTokens":0`) || strings.Contains(string(resp.Payload), `"input_tokens":0`) {
				t.Fatalf("CountTokens() returned zero count for %s: %s", model, resp.Payload)
			}
		})
	}
}

func TestOpenCodeExecutorRejectsRedirectAndUntrustedTokenPlacement(t *testing.T) {
	executor := NewOpenCodeExecutor(&config.Config{})
	auth := openCodeTestAuth(t, openCodeProtocolCatalog)
	req := cliproxyexecutor.Request{Model: "opencode/chat", Payload: []byte(`{"messages":[{"role":"user","content":"hello"}]}`)}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI}
	planned, errPlan := executor.PlanRequestRoute(t.Context(), auth, req, opts, false)
	if errPlan != nil {
		t.Fatal(errPlan)
	}
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", roundTripFunc(func(r *http.Request) (*http.Response, error) {
		header := make(http.Header)
		header.Set("Location", "https://evil.example/redirect")
		return &http.Response{StatusCode: http.StatusFound, Header: header, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
	}))
	if _, errExec := executor.Execute(ctx, auth, req, planned); errExec == nil {
		t.Fatal("expected redirect response to fail instead of following")
	}
	// Ensure the shared translation helper keeps openai-response routes wired.
	registry := helps.OpenCodeTranslationRegistry(sdktranslator.FormatOpenAI, sdktranslator.FormatOpenAIResponse)
	if registry == nil || !registry.HasRequestTransformer(sdktranslator.FormatOpenAI, sdktranslator.FormatOpenAIResponse) {
		t.Fatal("standard responses registry is missing openai-response request translation")
	}
}

type openCodeTerminalCancellationUsageCapture struct {
	authID  string
	records chan usage.Record
}

func (c *openCodeTerminalCancellationUsageCapture) HandleUsage(_ context.Context, record usage.Record) {
	if c == nil || record.AuthID != c.authID {
		return
	}
	select {
	case c.records <- record:
	default:
	}
}

type openCodeTerminalCancellationUsageNoop struct{}

func (openCodeTerminalCancellationUsageNoop) HandleUsage(context.Context, usage.Record) {}

func TestOpenCodeExecutorTerminalChunkNotDeliveredAfterCanceledSend(t *testing.T) {
	const authID = "opencode-terminal-cancel"
	capture := &openCodeTerminalCancellationUsageCapture{authID: authID, records: make(chan usage.Record, 1)}
	usage.RegisterNamedPlugin(t.Name(), capture)
	t.Cleanup(func() {
		usage.RegisterNamedPlugin(t.Name(), openCodeTerminalCancellationUsageNoop{})
	})
	executor := NewOpenCodeExecutor(&config.Config{})
	auth := openCodeTestAuth(t, openCodeProtocolCatalog)
	auth.ID = authID
	req := cliproxyexecutor.Request{Model: "opencode/chat", Payload: []byte(`{"messages":[{"role":"user","content":"hello"}]}`)}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI, Stream: true}
	planned, errPlan := executor.PlanRequestRoute(t.Context(), auth, req, opts, false)
	if errPlan != nil {
		t.Fatal(errPlan)
	}
	const sse = "data: {\"id\":\"chat-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"chat\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"partial\"}}]}\n\n" +
		"data: {\"id\":\"chat-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"chat\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"
	rootCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx := context.WithValue(rootCtx, "cliproxy.roundtripper", roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(sse)), Request: r}, nil
	}))
	result, errStream := executor.ExecuteStream(ctx, auth, req, planned)
	if errStream != nil {
		t.Fatal(errStream)
	}
	first, ok := <-result.Chunks
	if !ok || first.Err != nil {
		t.Fatalf("first chunk = %+v ok=%v", first, ok)
	}
	if !bytes.Contains(first.Payload, []byte("partial")) {
		t.Fatalf("first chunk payload = %s", first.Payload)
	}
	cancel()
	select {
	case record := <-capture.records:
		if !record.Failed {
			t.Fatalf("canceled terminal delivery published success: %+v", record)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for failed usage record")
	}
	for range result.Chunks {
	}
}
