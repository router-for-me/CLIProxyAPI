package executor

import (
	"bytes"
	"context"
	"github.com/MoeForge/moego/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	internalsignature "github.com/router-for-me/CLIProxyAPI/v8/internal/signature"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"google.golang.org/protobuf/encoding/protowire"
)

const testClaudeCAISSample = "CAISqwIKiAEIEBgCKkBHRlRBsNiptQUWfPoOhuQKwi5LnncZVO9bB5jqOs76D7uBtgktML0zqJtNmLHXHHcgD6lk4MQu4QBXzFd1lbC3Mg5jbGF1ZGUtZmFibGUtNTgBQgh0aGlua2luZ1okZDk3NDM5NzUtNGJiMC00OTM2LTllMjgtZDViMGQyMWJkYzQ4EgxCGh+XVFFFeySAjtAaDL/A1LltGu6MMJ+eXSIwsN0oBpDrqLv22UBfkMnTotnIbkvkOyb9xZHgigG6OZVHaI3gThm+maLKmgO5PrFLKlDFYp+YZksy/wKwszJlnLTPzAK+NUlfzagOE1ymtZTXhAYK260XyFYmg/te/C231+Fr/hoX+EJoUBnrn0gD7hqMISOT+TaFEuOXYsN517GfaxgB"

func testNativeGemini3ThoughtSignature() string {
	inner := protowire.AppendTag(nil, 1, protowire.BytesType)
	inner = protowire.AppendBytes(inner, []byte{0x01, 0x0c, 0x39, 0xd6, 0xc7, 0x34})
	encoded := protowire.AppendTag(nil, 2, protowire.BytesType)
	encoded = protowire.AppendBytes(encoded, inner)
	return base64.StdEncoding.EncodeToString(encoded)
}

func claudeRequestWithThinkingSignature(sig string) (cliproxyexecutor.Request, cliproxyexecutor.Options) {
	req := cliproxyexecutor.Request{
		Model: "gemini-2.5-flash",
		Payload: []byte(`{
		"model": "claude-3-7-sonnet-20250219",
		"messages": [
			{
				"role": "assistant",
				"content": [
					{"type": "thinking", "thinking": "Let me think...", "signature": "` + sig + `"},
					{"type": "text", "text": "Here is the response."}
				]
			},
			{
				"role": "user",
				"content": [
					{"type": "text", "text": "Follow up question."}
				]
			}
		]
	}`),
		Metadata: map[string]any{
			"cliproxy.resolved_api_key_model_info": &registry.ModelInfo{IsCompat: true},
		},
	}
	opts := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatClaude,
	}
	return req, opts
}

func TestGeminiExecutorExecute_SanitizesClaudeCAISSignature(t *testing.T) {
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
	auth := &cliproxyauth.Auth{
		Attributes: map[string]string{
			"api_key":  "test-api-key",
			"base_url": server.URL,
		},
	}

	req, opts := claudeRequestWithThinkingSignature(testClaudeCAISSample)

	_, err := executor.Execute(context.Background(), auth, req, opts)
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}

	if bytes.Contains(upstreamBody, []byte(testClaudeCAISSample)) {
		t.Fatalf("upstream request leaked raw Claude CAIS signature: %s", upstreamBody)
	}

	contents := ojson.GetBytes(upstreamBody, "contents").Array()
	for _, content := range contents {
		if content.Get("role").String() == "model" {
			for _, part := range content.Get("parts").Array() {
				if sig := part.Get("thoughtSignature").String(); sig == testClaudeCAISSample {
					t.Fatalf("model part thoughtSignature contains raw Claude CAIS signature: %s", upstreamBody)
				}
			}
		}
	}
}

func TestGeminiExecutorExecuteStream_SanitizesClaudeCAISSignature(t *testing.T) {
	var upstreamBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Fatalf("read request body: %v", errRead)
		}
		upstreamBody = append([]byte(nil), body...)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"chunk\"}]}}]}\n\n"))
	}))
	defer server.Close()

	executor := NewGeminiExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		Attributes: map[string]string{
			"api_key":  "test-api-key",
			"base_url": server.URL,
		},
	}

	req, opts := claudeRequestWithThinkingSignature(testClaudeCAISSample)

	res, err := executor.ExecuteStream(context.Background(), auth, req, opts)
	if err != nil {
		t.Fatalf("ExecuteStream() error = %v", err)
	}
	for range res.Chunks {
	}

	if bytes.Contains(upstreamBody, []byte(testClaudeCAISSample)) {
		t.Fatalf("upstream stream request leaked raw Claude CAIS signature: %s", upstreamBody)
	}
}

func TestGeminiExecutorCountTokens_SanitizesClaudeCAISSignature(t *testing.T) {
	var upstreamBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Fatalf("read request body: %v", errRead)
		}
		upstreamBody = append([]byte(nil), body...)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"totalTokens": 42}`))
	}))
	defer server.Close()

	executor := NewGeminiExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		Attributes: map[string]string{
			"api_key":  "test-api-key",
			"base_url": server.URL,
		},
	}

	req, opts := claudeRequestWithThinkingSignature(testClaudeCAISSample)

	_, err := executor.CountTokens(context.Background(), auth, req, opts)
	if err != nil {
		t.Fatalf("CountTokens() error = %v", err)
	}

	if bytes.Contains(upstreamBody, []byte(testClaudeCAISSample)) {
		t.Fatalf("upstream countTokens request leaked raw Claude CAIS signature: %s", upstreamBody)
	}
}

func TestGeminiExecutorExecute_FunctionCall_ReplacesClaudeSignatureWithBypass(t *testing.T) {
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

	executor := NewGeminiExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		Attributes: map[string]string{
			"api_key":  "test-api-key",
			"base_url": server.URL,
		},
	}

	reqPayload := []byte(`{
		"contents": [
			{
				"role": "model",
				"parts": [
					{
						"functionCall": {"name": "search", "args": {"q": "go"}},
						"thoughtSignature": "` + testClaudeCAISSample + `"
					}
				]
			},
			{
				"role": "user",
				"parts": [
					{
						"functionResponse": {"name": "search", "response": {"result": "found"}}
					}
				]
			}
		]
	}`)

	req := cliproxyexecutor.Request{
		Model:   "gemini-2.5-flash",
		Payload: reqPayload,
	}

	opts := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatGemini,
	}

	_, err := executor.Execute(context.Background(), auth, req, opts)
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}

	gotSig := ojson.GetBytes(upstreamBody, "contents.1.parts.0.thoughtSignature").String()
	if gotSig != internalsignature.GeminiSkipThoughtSignatureValidator {
		t.Fatalf("first functionCall thoughtSignature = %q, want bypass sentinel %q; upstreamBody=%s",
			gotSig, internalsignature.GeminiSkipThoughtSignatureValidator, upstreamBody)
	}
}

func TestGeminiExecutorExecute_PreservesNativeGeminiSignature(t *testing.T) {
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

	nativeSig := testNativeGemini3ThoughtSignature()
	executor := NewGeminiExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		Attributes: map[string]string{
			"api_key":  "test-api-key",
			"base_url": server.URL,
		},
	}

	reqPayload := []byte(`{
		"contents": [
			{
				"role": "model",
				"parts": [
					{
						"functionCall": {"name": "search", "args": {"q": "go"}},
						"thoughtSignature": "` + nativeSig + `"
					}
				]
			},
			{
				"role": "user",
				"parts": [
					{
						"functionResponse": {"name": "search", "response": {"result": "found"}}
					}
				]
			}
		]
	}`)

	req := cliproxyexecutor.Request{
		Model:   "gemini-2.5-flash",
		Payload: reqPayload,
	}

	opts := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatGemini,
	}

	_, err := executor.Execute(context.Background(), auth, req, opts)
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}

	gotSig := ojson.GetBytes(upstreamBody, "contents.1.parts.0.thoughtSignature").String()
	if gotSig != nativeSig {
		t.Fatalf("thoughtSignature = %q, want preserved native signature %q; upstreamBody=%s",
			gotSig, nativeSig, upstreamBody)
	}
}

func TestGeminiExecutorExecute_UnsignedRequestNotCorrupted(t *testing.T) {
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

	executor := NewGeminiExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		Attributes: map[string]string{
			"api_key":  "test-api-key",
			"base_url": server.URL,
		},
	}

	reqPayload := []byte(`{
		"contents": [
			{
				"role": "user",
				"parts": [{"text": "Hello world"}]
			}
		]
	}`)

	req := cliproxyexecutor.Request{
		Model:   "gemini-2.5-flash",
		Payload: reqPayload,
	}

	opts := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatGemini,
	}

	_, err := executor.Execute(context.Background(), auth, req, opts)
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}

	text := ojson.GetBytes(upstreamBody, "contents.0.parts.0.text").String()
	if text != "Hello world" {
		t.Fatalf("text = %q, want 'Hello world'; upstreamBody=%s", text, upstreamBody)
	}
}

func TestGeminiExecutorExecute_ClaudeToolCallsSeparatedByTextKeepBypassSignatures(t *testing.T) {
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
	auth := &cliproxyauth.Auth{
		Attributes: map[string]string{
			"api_key":  "test-api-key",
			"base_url": server.URL,
		},
	}

	req := cliproxyexecutor.Request{
		Model: "gemini-4-argon",
		Payload: []byte(`{
			"model": "gemini-4-argon",
			"max_tokens": 16,
			"tools": [{"name": "Read", "description": "read file", "input_schema": {"type": "object", "properties": {"p": {"type": "string"}}}}],
			"messages": [
				{"role": "user", "content": "read files"},
				{"role": "assistant", "content": [
					{"type": "tool_use", "id": "t1", "name": "Read", "input": {"p": "/x1"}},
					{"type": "text", "text": "more"},
					{"type": "tool_use", "id": "t2", "name": "Read", "input": {"p": "/x2"}}
				]},
				{"role": "user", "content": [
					{"type": "tool_result", "tool_use_id": "t1", "content": "ok"},
					{"type": "tool_result", "tool_use_id": "t2", "content": "ok"}
				]}
			]
		}`),
	}
	opts := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatClaude,
	}

	_, err := executor.Execute(context.Background(), auth, req, opts)
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}

	if got := ojson.GetBytes(upstreamBody, "contents.1.parts.0.thoughtSignature").String(); got != internalsignature.GeminiSkipThoughtSignatureValidator {
		t.Fatalf("first functionCall thoughtSignature = %q, want %q; upstreamBody=%s",
			got, internalsignature.GeminiSkipThoughtSignatureValidator, upstreamBody)
	}
	if got := ojson.GetBytes(upstreamBody, "contents.1.parts.1.text").String(); got != "more" {
		t.Fatalf("middle text part = %q, want 'more'; upstreamBody=%s", got, upstreamBody)
	}
	if got := ojson.GetBytes(upstreamBody, "contents.1.parts.2.thoughtSignature").String(); got != internalsignature.GeminiSkipThoughtSignatureValidator {
		t.Fatalf("functionCall after text thoughtSignature = %q, want %q; upstreamBody=%s",
			got, internalsignature.GeminiSkipThoughtSignatureValidator, upstreamBody)
	}
}

func geminiRequestWithThinkingSignature(sig string) (cliproxyexecutor.Request, cliproxyexecutor.Options) {
	req := cliproxyexecutor.Request{
		Model: "gemini-2.5-flash",
		Payload: []byte(`{
		"contents": [
			{
				"role": "model",
				"parts": [
					{"text": "Let me think...", "thought": true, "thoughtSignature": "` + sig + `"},
					{"text": "Here is the response."}
				]
			},
			{
				"role": "user",
				"parts": [
					{"text": "Follow up question."}
				]
			}
		]
	}`),
	}
	opts := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatGemini,
	}
	return req, opts
}

func TestGeminiVertexExecutorExecute_GeminiPayload_SanitizesClaudeCAISSignature(t *testing.T) {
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

	executor := NewGeminiVertexExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		Provider: "vertex",
		Attributes: map[string]string{
			"api_key":  "test-vertex-key",
			"base_url": server.URL,
		},
	}

	req, opts := geminiRequestWithThinkingSignature(testClaudeCAISSample)

	_, err := executor.Execute(context.Background(), auth, req, opts)
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}

	if bytes.Contains(upstreamBody, []byte(testClaudeCAISSample)) {
		t.Fatalf("vertex upstream request leaked raw Claude CAIS signature: %s", upstreamBody)
	}
}

func TestGeminiVertexExecutorExecuteStream_GeminiPayload_SanitizesClaudeCAISSignature(t *testing.T) {
	var upstreamBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Fatalf("read request body: %v", errRead)
		}
		upstreamBody = append([]byte(nil), body...)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"chunk\"}]}}]}\n\n"))
	}))
	defer server.Close()

	executor := NewGeminiVertexExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		Provider: "vertex",
		Attributes: map[string]string{
			"api_key":  "test-vertex-key",
			"base_url": server.URL,
		},
	}

	req, opts := geminiRequestWithThinkingSignature(testClaudeCAISSample)

	res, err := executor.ExecuteStream(context.Background(), auth, req, opts)
	if err != nil {
		t.Fatalf("ExecuteStream() error = %v", err)
	}
	for range res.Chunks {
	}

	if bytes.Contains(upstreamBody, []byte(testClaudeCAISSample)) {
		t.Fatalf("vertex stream upstream request leaked raw Claude CAIS signature: %s", upstreamBody)
	}
}

func TestGeminiVertexExecutorCountTokens_GeminiPayload_SanitizesClaudeCAISSignature(t *testing.T) {
	var upstreamBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Fatalf("read request body: %v", errRead)
		}
		upstreamBody = append([]byte(nil), body...)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"totalTokens": 42}`))
	}))
	defer server.Close()

	executor := NewGeminiVertexExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		Provider: "vertex",
		Attributes: map[string]string{
			"api_key":  "test-vertex-key",
			"base_url": server.URL,
		},
	}

	req, opts := geminiRequestWithThinkingSignature(testClaudeCAISSample)

	ctx := cliproxyexecutor.WithUpstreamAttemptTracker(context.Background())
	_, err := executor.CountTokens(ctx, auth, req, opts)
	if err != nil {
		t.Fatalf("CountTokens() error = %v", err)
	}
	if !cliproxyexecutor.UpstreamAttempted(ctx) {
		t.Fatal("CountTokens() did not mark the HTTP request as an upstream attempt")
	}

	if bytes.Contains(upstreamBody, []byte(testClaudeCAISSample)) {
		t.Fatalf("vertex countTokens upstream request leaked raw Claude CAIS signature: %s", upstreamBody)
	}
}

func TestGeminiVertexExecutorExecute_PreservesNativeGeminiSignature(t *testing.T) {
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

	nativeSig := testNativeGemini3ThoughtSignature()
	executor := NewGeminiVertexExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		Provider: "vertex",
		Attributes: map[string]string{
			"api_key":  "test-vertex-key",
			"base_url": server.URL,
		},
	}

	reqPayload := []byte(`{
		"contents": [
			{
				"role": "model",
				"parts": [
					{
						"functionCall": {"name": "search", "args": {"q": "go"}},
						"thoughtSignature": "` + nativeSig + `"
					}
				]
			},
			{
				"role": "user",
				"parts": [
					{
						"functionResponse": {"name": "search", "response": {"result": "found"}}
					}
				]
			}
		]
	}`)

	req := cliproxyexecutor.Request{
		Model:   "gemini-2.5-flash",
		Payload: reqPayload,
	}

	opts := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatGemini,
	}

	_, err := executor.Execute(context.Background(), auth, req, opts)
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}

	gotSig := ojson.GetBytes(upstreamBody, "contents.1.parts.0.thoughtSignature").String()
	if gotSig != nativeSig {
		t.Fatalf("thoughtSignature = %q, want preserved native signature %q; upstreamBody=%s",
			gotSig, nativeSig, upstreamBody)
	}
}

func TestGeminiVertexExecutorExecute_UnsignedRequestNotCorrupted(t *testing.T) {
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

	executor := NewGeminiVertexExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		Provider: "vertex",
		Attributes: map[string]string{
			"api_key":  "test-vertex-key",
			"base_url": server.URL,
		},
	}

	reqPayload := []byte(`{
		"contents": [
			{
				"role": "user",
				"parts": [{"text": "Hello world"}]
			}
		]
	}`)

	req := cliproxyexecutor.Request{
		Model:   "gemini-2.5-flash",
		Payload: reqPayload,
	}

	opts := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatGemini,
	}

	_, err := executor.Execute(context.Background(), auth, req, opts)
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}

	text := ojson.GetBytes(upstreamBody, "contents.0.parts.0.text").String()
	if text != "Hello world" {
		t.Fatalf("text = %q, want 'Hello world'; upstreamBody=%s", text, upstreamBody)
	}
}

// testVertexBareTinkThoughtSignature builds a synthetic Vertex AI bare-Tink
// signature: TINK prefix byte, the observed Vertex key id, then filler bytes.
func testVertexBareTinkThoughtSignature() string {
	payload := []byte{0x01, 0x8f, 0x3d, 0x6b, 0x5f}
	for len(payload) < 64 {
		payload = append(payload, byte(0xA0+len(payload)%0x20))
	}
	return base64.StdEncoding.EncodeToString(payload)
}

func TestGeminiExecutorExecute_VertexBareTinkSignatureFollowsAllowVertexSignatures(t *testing.T) {
	bareTinkSig := testVertexBareTinkThoughtSignature()
	tests := []struct {
		name  string
		allow bool
		want  string
	}{
		{name: "default replaces with bypass sentinel", allow: false, want: internalsignature.GeminiSkipThoughtSignatureValidator},
		{name: "opt-in preserves bare-Tink signature", allow: true, want: bareTinkSig},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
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

			attrs := map[string]string{
				"api_key":  "test-api-key",
				"base_url": server.URL,
			}
			if tc.allow {
				attrs[cliproxyauth.AttributeGeminiAllowVertexSignatures] = "true"
			}
			executor := NewGeminiExecutor(&config.Config{})
			req := cliproxyexecutor.Request{
				Model: "gemini-2.5-flash",
				Payload: []byte(`{"contents":[
					{"role":"model","parts":[{"functionCall":{"name":"search","args":{"q":"go"}},"thoughtSignature":"` + bareTinkSig + `"}]},
					{"role":"user","parts":[{"functionResponse":{"name":"search","response":{"result":"found"}}}]}
				]}`),
			}
			opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini}

			if _, err := executor.Execute(context.Background(), &cliproxyauth.Auth{Attributes: attrs}, req, opts); err != nil {
				t.Fatalf("Execute() error = %v", err)
			}
			if got := ojson.GetBytes(upstreamBody, "contents.1.parts.0.thoughtSignature").String(); got != tc.want {
				t.Fatalf("thoughtSignature = %q, want %q; upstreamBody=%s", got, tc.want, upstreamBody)
			}
		})
	}
}
