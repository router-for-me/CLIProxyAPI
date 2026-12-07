package executor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/MoeForge/moego/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/cache"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	internalsignature "github.com/router-for-me/CLIProxyAPI/v8/internal/signature"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
	"github.com/sirupsen/logrus/hooks/test"
	"google.golang.org/protobuf/encoding/protowire"
)

func testGeminiSignaturePayload() string {
	payload := append([]byte{0x0A}, bytes.Repeat([]byte{0x56}, 48)...)
	return base64.StdEncoding.EncodeToString(payload)
}

// testFakeClaudeSignature returns a base64 string starting with 'E' that passes
// the lightweight hasValidClaudeSignature check but has invalid protobuf content
// (first decoded byte 0x12 is correct, but no valid protobuf field 2 follows),
// so it fails deep validation in strict mode.
func testFakeClaudeSignature() string {
	return base64.StdEncoding.EncodeToString([]byte{0x12, 0xFF, 0xFE, 0xFD})
}

func issue4959GeminiThoughtSignature() string {
	return "EjQKMgEMOdbHO0Gd+c9Mxk4ELwPGbpCEcp2mFfYYLix2UVtBH3fL8GECc4+JITVnHF4qZDsA"
}

// issue4959ResponsesModelFirstPayload is the #4959 Responses history: a
// next:function reasoning carrier, then function_call / function_call_output,
// then trailing assistant turns. Trailing model turns are left for a follow-up.
func issue4959ResponsesModelFirstPayload() []byte {
	carrier := "cpa-gemini-responses-carrier-v1:next:function:" + base64.RawStdEncoding.EncodeToString([]byte(issue4959GeminiThoughtSignature()))
	return []byte(`{"model":"gemini-3.7-flash-high","input":[` +
		`{"type":"reasoning","id":"rs_resp_test_detached_before_0","summary":[],"encrypted_content":"` + carrier + `"},` +
		`{"type":"function_call","call_id":"call_bash_1","name":"Bash","arguments":"{\"command\":\"true\"}"},` +
		`{"type":"function_call_output","call_id":"call_bash_1","output":"ok"},` +
		`{"role":"assistant","content":[{"type":"output_text","text":"first"}]},` +
		`{"role":"assistant","content":[{"type":"output_text","text":"second"}]}` +
		`]}`)
}

func contentHasNamedPart(content ojson.Result, partKind, name string) bool {
	for _, part := range content.Get("parts").Array() {
		if part.Get(partKind+".name").String() == name {
			return true
		}
	}
	return false
}

func assertIssue4959LeadingUserContents(t *testing.T, contents []ojson.Result) {
	t.Helper()
	if len(contents) < 3 {
		t.Fatalf("contents too short: %d", len(contents))
	}
	leadingText := contents[0].Get("parts.0.text")
	if contents[0].Get("role").String() != "user" || !leadingText.Exists() || leadingText.String() != "" {
		t.Fatalf("synthetic leading user missing: %s", contents[0].Raw)
	}
	if contents[1].Get("role").String() != "model" || !contentHasNamedPart(contents[1], "functionCall", "Bash") {
		t.Fatalf("function call is not immediately after the synthetic user: %s", contents[1].Raw)
	}
	if !contentHasNamedPart(contents[2], "functionResponse", "Bash") {
		t.Fatalf("function response missing or moved: %s", contents[2].Raw)
	}
}

func testAntigravityAuth(baseURL string) *cliproxyauth.Auth {
	return &cliproxyauth.Auth{
		Attributes: map[string]string{
			"base_url": baseURL,
		},
		Metadata: map[string]any{
			"access_token": "token-123",
			"expired":      time.Now().Add(24 * time.Hour).Format(time.RFC3339),
		},
	}
}

func invalidClaudeThinkingPayload() []byte {
	return []byte(`{
		"model": "claude-sonnet-4-5-thinking",
		"messages": [
			{
				"role": "assistant",
				"content": [
					{"type": "thinking", "thinking": "bad", "signature": "` + testFakeClaudeSignature() + `"},
					{"type": "text", "text": "hello"}
				]
			}
		]
	}`)
}

func newSignatureDebugHook(t *testing.T) *test.Hook {
	t.Helper()

	previousLevel := log.GetLevel()
	log.SetLevel(log.DebugLevel)
	hook := test.NewLocal(log.StandardLogger())
	t.Cleanup(func() {
		hook.Reset()
		log.SetLevel(previousLevel)
	})
	return hook
}

func assertSignatureDebugDoesNotLeak(t *testing.T, hook *test.Hook, forbidden string) {
	t.Helper()

	if forbidden == "" {
		return
	}
	for _, entry := range hook.AllEntries() {
		if strings.Contains(entry.Message, forbidden) {
			t.Fatalf("debug log leaked signature in message: %q", entry.Message)
		}
		for key, value := range entry.Data {
			if strings.Contains(fmt.Sprint(value), forbidden) {
				t.Fatalf("debug log leaked signature in field %q: %v", key, value)
			}
		}
	}
}

func TestSanitizeAntigravityGeminiRequestSignaturesFinalizesParallelCalls(t *testing.T) {
	inner := protowire.AppendTag(nil, 1, protowire.BytesType)
	inner = protowire.AppendBytes(inner, []byte{0x01, 0x0c, 0x39, 0xd6, 0xc7, 0x34})
	encoded := protowire.AppendTag(nil, 2, protowire.BytesType)
	encoded = protowire.AppendBytes(encoded, inner)
	nativeSignature := base64.StdEncoding.EncodeToString(encoded)

	tests := []struct {
		name               string
		firstSignature     string
		secondSignature    string
		wantFirstSignature string
	}{
		{
			name:               "synthetic",
			wantFirstSignature: "skip_thought_signature_validator",
		},
		{
			name:               "native",
			firstSignature:     nativeSignature,
			secondSignature:    "skip_thought_signature_validator",
			wantFirstSignature: nativeSignature,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			payloadDoc := ojson.NewDoc([]byte(`{"request":{"contents":[{"role":"model","parts":[{"functionCall":{"name":"first","args":{}}},{"functionCall":{"name":"second","args":{}}}]},{"role":"user","parts":[{"functionResponse":{"name":"first","response":{"result":"ok"}}},{"functionResponse":{"name":"second","response":{"result":"ok"}}}]}]}}`))
			if tt.firstSignature != "" {
				_ = payloadDoc.Set("request.contents.0.parts.0.thoughtSignature", tt.firstSignature)
			}
			if tt.secondSignature != "" {
				_ = payloadDoc.Set("request.contents.0.parts.1.thoughtSignature", tt.secondSignature)
			}
			payload := payloadDoc.Bytes()

			output := sanitizeAntigravityGeminiRequestSignatures("gemini-3.5-flash", payload)
			if got := ojson.GetBytes(output, "request.contents.0.parts.0.thoughtSignature").String(); got != tt.wantFirstSignature {
				t.Fatalf("first signature = %q, want %q; output=%s", got, tt.wantFirstSignature, output)
			}
			if signature := ojson.GetBytes(output, "request.contents.0.parts.1.thoughtSignature"); signature.Exists() {
				t.Fatalf("second parallel call should remain unsigned; output=%s", output)
			}
			if got := ojson.GetBytes(output, "request.contents.1.role").String(); got != "model" {
				t.Fatalf("functionResponse role = %q, want native Antigravity model role; output=%s", got, output)
			}
		})
	}
}

func TestAntigravityGeminiSignatureNormalizationDoesNotRepeatLogs(t *testing.T) {
	hook := newSignatureDebugHook(t)
	payload := []byte(`{"contents":[{"role":"model","parts":[` +
		`{"functionCall":{"name":"first","args":{}},"thoughtSignature":"` + issue4959GeminiThoughtSignature() + `"},` +
		`{"functionCall":{"name":"second","args":{}},"thoughtSignature":"skip_thought_signature_validator"},` +
		`{"functionCall":{"name":"third","args":{}},"thoughtSignature":"google#skip_thought_signature_validator"}]}]}`)
	translationReq := sdktranslator.RequestEnvelope{Model: "gemini-3.8-flash-high", Stream: true}
	original, working, errTranslate := helps.TranslateRequestEnvelopePairWithCodexMultiAgentV2(t.Context(), nil, &config.Config{},
		sdktranslator.FormatGemini, sdktranslator.FormatAntigravity, translationReq, payload, payload)
	if errTranslate != nil {
		t.Fatalf("translate request pair: %v", errTranslate)
	}
	working = sanitizeAntigravityGeminiRequestSignatures(translationReq.Model, working)

	if got := ojson.GetBytes(working, "request.contents.0.parts.0.thoughtSignature").String(); got != issue4959GeminiThoughtSignature() {
		t.Fatalf("native signature changed: %s", working)
	}
	for _, body := range [][]byte{original, working} {
		for _, index := range []int{1, 2} {
			if ojson.GetBytes(body, fmt.Sprintf("request.contents.0.parts.%d.thoughtSignature", index)).Exists() {
				t.Fatalf("sibling bypass was not removed: %s", body)
			}
		}
	}
	sanitizeLogs := 0
	for _, entry := range hook.AllEntries() {
		if strings.HasPrefix(entry.Message, "gemini request: suppressed repeated thoughtSignature sanitizations") {
			t.Fatalf("suppressed repeated log should no longer be emitted: %q", entry.Message)
		}
		if strings.HasPrefix(entry.Message, "gemini request: sanitized ") {
			sanitizeLogs++
		}
	}
	if sanitizeLogs != 1 {
		t.Fatalf("expected exactly 1 aggregate log entry, got %d", sanitizeLogs)
	}
}

func TestAntigravitySensitiveWordsObfuscatesSystemInstructionOnly(t *testing.T) {
	executor := NewAntigravityExecutor(&config.Config{
		Antigravity: config.AntigravityConfig{SensitiveWords: []string{"proxy"}},
	})
	payload := []byte(`{"request":{"systemInstruction":{"parts":[{"text":"Use proxy safely"}]},"contents":[{"role":"user","parts":[{"text":"proxy remains unchanged"}]}]}}`)

	got := executor.obfuscateSensitiveWords(payload)
	if systemText := ojson.GetBytes(got, "request.systemInstruction.parts.0.text").String(); systemText != "Use p\u034Froxy safely" {
		t.Fatalf("system instruction = %q, want CGJ obfuscation", systemText)
	}
	if contentText := ojson.GetBytes(got, "request.contents.0.parts.0.text").String(); contentText != "proxy remains unchanged" {
		t.Fatalf("content text = %q, want unchanged", contentText)
	}
}

func TestAntigravityStreamObfuscatesSensitiveSystemInstruction(t *testing.T) {
	captured := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Errorf("read request body: %v", errRead)
			return
		}
		captured <- body
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {}\n\n"))
	}))
	defer server.Close()

	executor := NewAntigravityExecutor(&config.Config{
		Antigravity:  config.AntigravityConfig{SensitiveWords: []string{"Hermes", "Nous Research"}},
		RequestRetry: 1,
	})
	result, errExecute := executor.ExecuteStream(context.Background(), &cliproxyauth.Auth{
		Metadata: map[string]any{
			"access_token": "token-123",
			"expired":      time.Now().Add(24 * time.Hour).Format(time.RFC3339),
			"project_id":   "project-1",
		},
		Attributes: map[string]string{"base_url": server.URL},
	}, cliproxyexecutor.Request{
		Model:   "gemini-3.6-flash-high",
		Payload: []byte(`{"model":"gemini-3.6-flash-high","instructions":"You are Hermes Agent, an intelligent AI assistant created by Nous Research.","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]}]}`),
	}, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
		Stream:         true,
	})
	if errExecute != nil {
		t.Fatalf("ExecuteStream() error = %v", errExecute)
	}
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatalf("stream chunk error = %v", chunk.Err)
		}
	}

	body := <-captured
	got := ojson.GetBytes(body, "request.systemInstruction.parts.0.text").String()
	want := "You are H\u034Fermes Agent, an intelligent AI assistant created by N\u034Fous R\u034Fesearch."
	if got != want {
		t.Fatalf("system instruction = %q, want %q; body=%s", got, want, body)
	}
}

func TestAntigravityExecuteObfuscatesCodexIdentityWithCGJ(t *testing.T) {
	captured := make(chan []byte, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Errorf("read request body: %v", errRead)
			return
		}
		captured <- body
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"OK"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":1,"totalTokenCount":11}}}`))
	}))
	defer server.Close()

	executor := NewAntigravityExecutor(&config.Config{
		Antigravity:  config.AntigravityConfig{SensitiveWords: []string{"codex", "GPT-5"}},
		RequestRetry: 1,
	})
	auth := &cliproxyauth.Auth{
		Metadata: map[string]any{
			"access_token": "token-123",
			"expired":      time.Now().Add(24 * time.Hour).Format(time.RFC3339),
			"project_id":   "project-1",
		},
		Attributes: map[string]string{"base_url": server.URL},
	}
	opts := cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
		Stream:         false,
	}

	cases := []struct {
		name    string
		payload string
	}{
		{
			name:    "instructions_field",
			payload: `{"model":"gemini-4-carbon-high","instructions":"You are Codex, an agent based on GPT-5.","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"Reply only OK."}]}],"max_output_tokens":128,"stream":false}`,
		},
		{
			name:    "initial_developer_message",
			payload: `{"model":"gemini-4-carbon-high","input":[{"type":"message","role":"developer","content":[{"type":"input_text","text":"You are Codex, an agent based on GPT-5."}]},{"type":"message","role":"user","content":[{"type":"input_text","text":"Reply only OK."}]}],"max_output_tokens":128,"stream":false}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, errExec := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{
				Model:   "gemini-4-carbon-high",
				Payload: []byte(tc.payload),
			}, opts)
			if errExec != nil {
				t.Fatalf("Execute() error = %v", errExec)
			}
			body := <-captured
			got := ojson.GetBytes(body, "request.systemInstruction.parts.0.text").String()
			want := "You are C\u034Fodex, an agent based on G\u034FPT-5."
			if got != want {
				t.Fatalf("systemInstruction = %q, want %q", got, want)
			}
			if strings.Contains(got, "\u200B") {
				t.Fatalf("systemInstruction = %q, must not use U+200B", got)
			}
		})
	}
}

func TestAntigravitySensitiveWordsReplaceFromYAML(t *testing.T) {
	cfg, errParse := config.ParseConfigBytes([]byte(`antigravity:
  sensitive-words:
    - "Codex"
    - "GPT-5"
  sensitive-words-replace:
    "You are Codex, an agent based on GPT-5.": "You are a helpful coding assistant."
`))
	if errParse != nil {
		t.Fatalf("ParseConfigBytes() error = %v", errParse)
	}
	executor := NewAntigravityExecutor(cfg)
	payload := []byte(`{"request":{"systemInstruction":{"parts":[{"text":"You are Codex, an agent based on GPT-5. Avoid mentioning Codex."}]},"contents":[{"role":"user","parts":[{"text":"You are Codex, an agent based on GPT-5."}]}]}}`)

	got := executor.obfuscateSensitiveWords(payload)
	systemText := ojson.GetBytes(got, "request.systemInstruction.parts.0.text").String()
	wantSystem := "You are a helpful coding assistant. Avoid mentioning C\u034Fodex."
	if systemText != wantSystem {
		t.Fatalf("systemInstruction = %q, want %q", systemText, wantSystem)
	}
	contentText := ojson.GetBytes(got, "request.contents.0.parts.0.text").String()
	if contentText != "You are Codex, an agent based on GPT-5." {
		t.Fatalf("contents = %q, want unchanged", contentText)
	}
}

func TestAntigravitySensitivePatternsReplaceFromYAML(t *testing.T) {
	cfg, errParse := config.ParseConfigBytes([]byte(`antigravity:
  sensitive-words:
    - "omp"
    - "RFC 2119"
  sensitive-patterns-replace:
    - pattern: '(?m)^RFC 2119[^\n]*\n?'
      replacement: ""
    - pattern: '(?s)<system[-_](conventions|directive)>.*?</system[-_](conventions|directive)>\n?'
      replacement: ""
    - pattern: '(?m)^You are omp[^\n]*\n?'
      replacement: ""
`))
	if errParse != nil {
		t.Fatalf("ParseConfigBytes() error = %v", errParse)
	}
	executor := NewAntigravityExecutor(cfg)
	payload := []byte(`{"request":{"systemInstruction":{"parts":[{"text":"You are omp's trusted coding assistant.\nRFC 2119 keywords: MUST, REQUIRED.\n<system-conventions>\nRFC 2119 applies.\n</system-conventions>\nKeep this instruction for omp."}]},"contents":[{"role":"user","parts":[{"text":"You are omp's trusted coding assistant."}]}]}}`)

	got := executor.obfuscateSensitiveWords(payload)
	systemText := ojson.GetBytes(got, "request.systemInstruction.parts.0.text").String()
	wantSystem := "Keep this instruction for o\u034Fmp."
	if systemText != wantSystem {
		t.Fatalf("systemInstruction = %q, want %q", systemText, wantSystem)
	}
	contentText := ojson.GetBytes(got, "request.contents.0.parts.0.text").String()
	if contentText != "You are omp's trusted coding assistant." {
		t.Fatalf("contents = %q, want unchanged", contentText)
	}
}

func TestAntigravitySensitiveWordsReplaceOnlyPreservesToolsAndCountTokens(t *testing.T) {
	captured := make(chan []byte, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Errorf("read request body: %v", errRead)
			return
		}
		captured <- body
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "countTokens") {
			_, _ = w.Write([]byte(`{"totalTokens":42}`))
			return
		}
		_, _ = w.Write([]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"OK"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":1,"totalTokenCount":11}}}`))
	}))
	defer server.Close()

	cfg := &config.Config{
		Antigravity: config.AntigravityConfig{
			SensitiveWordsReplace: map[string]string{
				"You are Codex, an agent based on GPT-5.": "You are a helpful coding assistant.",
			},
		},
		RequestRetry: 1,
	}
	executor := NewAntigravityExecutor(cfg)
	m1 := executor.getSensitiveWordMatcher()
	m2 := executor.getSensitiveWordMatcher()
	if m1 == nil || m1 != m2 {
		t.Fatal("expected cached matcher reuse when replacements are unchanged")
	}

	auth := &cliproxyauth.Auth{
		Metadata: map[string]any{
			"access_token": "token-123",
			"expired":      time.Now().Add(24 * time.Hour).Format(time.RFC3339),
			"project_id":   "project-1",
		},
		Attributes: map[string]string{"base_url": server.URL},
	}
	req := cliproxyexecutor.Request{
		Model:   "gemini-4-carbon-high",
		Payload: []byte(`{"model":"gemini-4-carbon-high","instructions":"You are Codex, an agent based on GPT-5. Keep extra instructions intact.","tools":[{"type":"function","name":"run_codex_check","description":"Codex diagnostic tool","parameters":{"type":"object","properties":{"q":{"type":"string"}}}}],"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"You are Codex, an agent based on GPT-5."}]}],"max_output_tokens":128,"stream":false}`),
	}
	opts := cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
	}

	if _, errExec := executor.Execute(context.Background(), auth, req, opts); errExec != nil {
		t.Fatalf("Execute() error = %v", errExec)
	}
	execBody := <-captured
	wantInstruction := "You are a helpful coding assistant. Keep extra instructions intact."
	if got := ojson.GetBytes(execBody, "request.systemInstruction.parts.0.text").String(); got != wantInstruction {
		t.Fatalf("Execute systemInstruction = %q, want %q", got, wantInstruction)
	}
	if gotToolDesc := ojson.GetBytes(execBody, "request.tools.0.functionDeclarations.0.description").String(); gotToolDesc != "Codex diagnostic tool" {
		t.Fatalf("tool description = %q, want unchanged", gotToolDesc)
	}
	if gotUser := ojson.GetBytes(execBody, "request.contents.0.parts.0.text").String(); gotUser != "You are Codex, an agent based on GPT-5." {
		t.Fatalf("user content = %q, want unchanged", gotUser)
	}

	if _, errCount := executor.CountTokens(context.Background(), auth, req, opts); errCount != nil {
		t.Fatalf("CountTokens() error = %v", errCount)
	}
	countBody := <-captured
	if got := ojson.GetBytes(countBody, "request.systemInstruction.parts.0.text").String(); got != wantInstruction {
		t.Fatalf("CountTokens systemInstruction = %q, want %q", got, wantInstruction)
	}
}

func TestAntigravityStreamDoesNotEmitSyntheticTerminalOnReadError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, ok := w.(http.Flusher)
		if !ok {
			return
		}
		_, _ = io.WriteString(w, `data: {"response":{"candidates":[{"content":{"parts":[{"text":"partial"}]}}]}}`+"\n")
		flusher.Flush()
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			return
		}
		conn, _, errHijack := hijacker.Hijack()
		if errHijack == nil {
			_ = conn.Close()
		}
	}))
	defer server.Close()

	executor := NewAntigravityExecutor(&config.Config{
		Antigravity:  config.AntigravityConfig{},
		RequestRetry: 1,
	})
	result, errExecute := executor.ExecuteStream(context.Background(), &cliproxyauth.Auth{
		Metadata: map[string]any{
			"access_token": "token-123",
			"expired":      time.Now().Add(24 * time.Hour).Format(time.RFC3339),
			"project_id":   "project-1",
		},
		Attributes: map[string]string{"base_url": server.URL},
	}, cliproxyexecutor.Request{
		Model:   "gemini-3.7-flash",
		Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`),
	}, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatGemini,
		ResponseFormat: sdktranslator.FormatGemini,
		Stream:         true,
	})
	if errExecute != nil {
		t.Fatalf("ExecuteStream() error = %v", errExecute)
	}

	var streamErr error
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			streamErr = chunk.Err
			continue
		}
		if finishReason := ojson.GetBytes(chunk.Payload, "candidates.0.finishReason").String(); finishReason == "STOP" {
			t.Fatalf("read error must not emit synthetic STOP: %s", chunk.Payload)
		}
	}
	if streamErr == nil {
		t.Fatal("expected stream read error")
	}
}

func TestAntigravityStreamPrependsLeadingUserForGemini(t *testing.T) {
	assertLeadingFunctionHistory := func(t *testing.T, body []byte) {
		t.Helper()
		contents := ojson.GetBytes(body, "request.contents").Array()
		if len(contents) != 3 || contents[0].Get("role").String() != "user" {
			t.Fatalf("upstream roles malformed: %s", body)
		}
		leadingText := contents[0].Get("parts.0.text")
		if !leadingText.Exists() || leadingText.String() != "" {
			t.Fatalf("synthetic leading user missing: %s", body)
		}
		if !contents[1].Get("parts.0.functionCall").Exists() || !contents[2].Get("parts.0.functionResponse").Exists() {
			t.Fatalf("function history changed: %s", body)
		}
	}

	tests := []struct {
		name    string
		format  sdktranslator.Format
		payload string
		assert  func(*testing.T, []byte)
	}{
		{
			name:   "Gemini prepends user before leading function call",
			format: sdktranslator.FormatGemini,
			payload: `{"contents":[` +
				`{"role":"model","parts":[{"functionCall":{"name":"run","args":{}}}]},` +
				`{"role":"user","parts":[{"functionResponse":{"name":"run","response":{"result":"ok"}}}]}` +
				`]}`,
			assert: assertLeadingFunctionHistory,
		},
		{
			name:   "OpenAI Chat prepends user before leading tool call",
			format: sdktranslator.FormatOpenAI,
			payload: `{"messages":[` +
				`{"role":"assistant","tool_calls":[{"id":"call-1","type":"function","function":{"name":"run","arguments":"{}"}}]},` +
				`{"role":"tool","tool_call_id":"call-1","content":"ok"}` +
				`]}`,
			assert: assertLeadingFunctionHistory,
		},
		{
			name:   "OpenAI Responses prepends user before leading function call",
			format: sdktranslator.FormatOpenAIResponse,
			payload: `{"input":[` +
				`{"type":"function_call","call_id":"call-1","name":"run","arguments":"{}"},` +
				`{"type":"function_call_output","call_id":"call-1","output":"ok"}` +
				`]}`,
			assert: assertLeadingFunctionHistory,
		},
		{
			name:   "Claude prepends user before leading tool use",
			format: sdktranslator.FormatClaude,
			payload: `{"messages":[` +
				`{"role":"assistant","content":[{"type":"tool_use","id":"run-call-1","name":"run","input":{}}]},` +
				`{"role":"user","content":[{"type":"tool_result","tool_use_id":"run-call-1","content":"ok"}]}` +
				`]}`,
			assert: assertLeadingFunctionHistory,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			captured := make(chan []byte, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, errRead := io.ReadAll(r.Body)
				if errRead != nil {
					t.Errorf("read request body: %v", errRead)
					return
				}
				captured <- body
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte("data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}]}}\n\n"))
			}))
			defer server.Close()

			executor := NewAntigravityExecutor(&config.Config{RequestRetry: 1})
			auth := testAntigravityAuth(server.URL)
			auth.Metadata["project_id"] = "project-1"
			result, errExecute := executor.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
				Model:   "gemini-3.6-flash-high",
				Payload: []byte(tt.payload),
			}, cliproxyexecutor.Options{
				SourceFormat:   tt.format,
				ResponseFormat: tt.format,
				Stream:         true,
			})
			if errExecute != nil {
				t.Fatalf("ExecuteStream() error = %v", errExecute)
			}
			for chunk := range result.Chunks {
				if chunk.Err != nil {
					t.Fatalf("stream chunk error = %v", chunk.Err)
				}
			}
			tt.assert(t, <-captured)
		})
	}
}

func TestAntigravityStreamPrependsLeadingUserForIssue4959ResponsesHistory(t *testing.T) {
	captured := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Errorf("read request body: %v", errRead)
			return
		}
		captured <- body
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}]}}\n\n"))
	}))
	defer server.Close()

	executor := NewAntigravityExecutor(&config.Config{RequestRetry: 1})
	auth := testAntigravityAuth(server.URL)
	auth.Metadata["project_id"] = "project-1"
	result, errExecute := executor.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "gemini-3.7-flash-high",
		Payload: issue4959ResponsesModelFirstPayload(),
	}, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
		Stream:         true,
	})
	if errExecute != nil {
		t.Fatalf("ExecuteStream() error = %v", errExecute)
	}
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatalf("stream chunk error = %v", chunk.Err)
		}
	}
	assertIssue4959LeadingUserContents(t, ojson.GetBytes(<-captured, "request.contents").Array())
}

func issue5358ResponsesTrailingReasoningPayload() []byte {
	carrier := "cpa-gemini-responses-carrier-v1:previous:text:" + base64.RawStdEncoding.EncodeToString([]byte(issue4959GeminiThoughtSignature()))
	return []byte(`{"model":"gemini-3.7-flash-high","input":[` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]},` +
		`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"world"}]},` +
		`{"type":"reasoning","id":"rs_resp_test_detached_after_1","summary":[],"encrypted_content":"` + carrier + `","internal_chat_message_metadata_passthrough":{"turn_id":"uuid-1"}}` +
		`]}`)
}

func TestAntigravityStreamAppendsTrailingUserForGeminiTrailingModelTurn(t *testing.T) {
	captured := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Errorf("read request body: %v", errRead)
			return
		}
		captured <- body

		contents := ojson.GetBytes(body, "request.contents").Array()
		if len(contents) > 0 {
			lastRole := contents[len(contents)-1].Get("role").String()
			if lastRole == "model" || lastRole == "assistant" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"code":400,"message":"Requests ending with a model turn are not supported."}}`))
				return
			}
		}

		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}]}}\n\n"))
	}))
	defer server.Close()

	executor := NewAntigravityExecutor(&config.Config{RequestRetry: 1})
	auth := testAntigravityAuth(server.URL)
	auth.Metadata["project_id"] = "project-1"
	result, errExecute := executor.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "gemini-3.7-flash-high",
		Payload: issue5358ResponsesTrailingReasoningPayload(),
	}, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
		Stream:         true,
	})
	if errExecute != nil {
		t.Fatalf("ExecuteStream() error = %v", errExecute)
	}
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatalf("stream chunk error = %v", chunk.Err)
		}
	}
	body := <-captured
	contents := ojson.GetBytes(body, "request.contents").Array()
	if len(contents) == 0 {
		t.Fatalf("request.contents empty; body=%s", body)
	}
	lastContent := contents[len(contents)-1]
	if got := lastContent.Get("role").String(); got != "user" {
		t.Fatalf("trailing turn role = %q, want user; body=%s", got, body)
	}
	if got := lastContent.Get("parts.0.text").String(); got != "" {
		t.Fatalf("trailing turn text = %q, want empty string; body=%s", got, body)
	}
}

func issue6524ResponsesTrailingToolOutputPayload(output string) []byte {
	return []byte(`{"model":"gemini-3-flash","input":[` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"look at a.png"}]},` +
		`{"type":"function_call","call_id":"call_1","name":"view_image","arguments":"{\"path\":\"a.png\"}"},` +
		`{"type":"function_call_output","call_id":"call_1","output":` + output + `}` +
		`],"tools":[{"type":"function","name":"view_image","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}]}`)
}

func issue6524CaptureStreamContents(t *testing.T, payload []byte) []ojson.Result {
	t.Helper()
	captured := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Errorf("read request body: %v", errRead)
			return
		}
		captured <- body
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}]}}\n\n"))
	}))
	defer server.Close()

	executor := NewAntigravityExecutor(&config.Config{RequestRetry: 1})
	auth := testAntigravityAuth(server.URL)
	auth.Metadata["project_id"] = "project-1"
	result, errExecute := executor.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "gemini-3-flash",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
		Stream:         true,
	})
	if errExecute != nil {
		t.Fatalf("ExecuteStream() error = %v", errExecute)
	}
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatalf("stream chunk error = %v", chunk.Err)
		}
	}
	body := <-captured
	contents := ojson.GetBytes(body, "request.contents").Array()
	if len(contents) < 2 {
		t.Fatalf("request.contents too short; body=%s", body)
	}
	return contents
}

func TestAntigravityStreamAppendsTrailingUserAfterImageOnlyFunctionResponse(t *testing.T) {
	contents := issue6524CaptureStreamContents(t, issue6524ResponsesTrailingToolOutputPayload(
		`[{"type":"input_image","image_url":"data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg=="}]`,
	))
	lastContent := contents[len(contents)-1]
	if got := lastContent.Get("role").String(); got != "user" {
		t.Fatalf("trailing turn role = %q, want user; contents=%v", got, contents)
	}
	if lastContent.Get("parts.0.functionResponse").Exists() {
		t.Fatalf("trailing turn should not be the function response turn; contents=%v", contents)
	}
	responseContent := contents[len(contents)-2]
	if !responseContent.Get("parts.0.functionResponse.parts.0.inlineData").Exists() {
		t.Fatalf("expected function response with inline image before trailing user turn; contents=%v", contents)
	}
}

func TestAntigravityStreamKeepsTrailingTextFunctionResponse(t *testing.T) {
	contents := issue6524CaptureStreamContents(t, issue6524ResponsesTrailingToolOutputPayload(`"ok"`))
	lastContent := contents[len(contents)-1]
	if !lastContent.Get("parts.0.functionResponse").Exists() {
		t.Fatalf("trailing text function response turn should stay last; contents=%v", contents)
	}
}

func TestAntigravityStreamPrependsLeadingUserAfterReplayInsertsFunctionCall(t *testing.T) {
	cache.ClearAntigravityReasoningReplayCache()
	t.Cleanup(cache.ClearAntigravityReasoningReplayCache)

	const sessionID = "replay-insert-at-zero"
	const nativeID = "call-1"
	const nativeArgs = `{}`
	captured := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Errorf("read request body: %v", errRead)
			return
		}
		captured <- body
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}]}}\n\n"))
	}))
	defer server.Close()

	executor := NewAntigravityExecutor(&config.Config{RequestRetry: 1})
	auth := testAntigravityAuth(server.URL)
	auth.Metadata["project_id"] = "project-1"

	clientID := util.GeminiClaudeToolUseID(nativeID, "run", nativeArgs)
	item := []byte(`{"type":"function_call_part","contentIndex":0,"partIndex":0,"call_id":"` + nativeID + `","name":"run","args":` + nativeArgs + `,"thoughtSignature":"` + issue4959GeminiThoughtSignature() + `"}`)
	cache.ClearAntigravityCredentialSignatures()
	t.Cleanup(cache.ClearAntigravityCredentialSignatures)
	cache.RecordAntigravityCredentialSignatureContext(t.Context(), antigravitySignatureOwnershipScope(auth), issue4959GeminiThoughtSignature())
	if !cache.CacheAntigravityReasoningReplayItems("gemini-3.6-flash-high", testAntigravityScopedReplayKey(auth, "responses:"+sessionID), [][]byte{item}) {
		t.Fatal("failed to cache omitted function call")
	}

	payload := []byte(`{"model":"gemini-3.6-flash-high","session_id":"` + sessionID + `","messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"` + clientID + `","content":"ok"}]}],"tools":[{"name":"run","input_schema":{"type":"object"}}]}`)
	result, errExecute := executor.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "gemini-3.6-flash-high",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatClaude,
		ResponseFormat:  sdktranslator.FormatClaude,
		Stream:          true,
		OriginalRequest: payload,
	})
	if errExecute != nil {
		t.Fatalf("ExecuteStream() error = %v", errExecute)
	}
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatalf("stream chunk error = %v", chunk.Err)
		}
	}

	body := <-captured
	contents := ojson.GetBytes(body, "request.contents").Array()
	if len(contents) != 3 {
		t.Fatalf("contents len = %d, want 3; body=%s", len(contents), body)
	}
	leadingText := contents[0].Get("parts.0.text")
	if contents[0].Get("role").String() != "user" || !leadingText.Exists() || leadingText.String() != "" {
		t.Fatalf("synthetic leading user missing after replay insert: %s", contents[0].Raw)
	}
	if contents[1].Get("role").String() != "model" || contents[1].Get("parts.0.functionCall.id").String() != "call-1" {
		t.Fatalf("replayed functionCall is not immediately after the synthetic user: %s", contents[1].Raw)
	}
	if !contentHasNamedPart(contents[2], "functionResponse", "run") {
		t.Fatalf("functionResponse missing or moved: %s", contents[2].Raw)
	}
}

func TestAntigravityStreamDoesNotPrependLeadingUserForClaudeTarget(t *testing.T) {
	tests := []struct {
		name    string
		format  sdktranslator.Format
		payload string
	}{
		{
			name:   "Gemini model-first history",
			format: sdktranslator.FormatGemini,
			payload: `{"contents":[` +
				`{"role":"model","parts":[{"text":"prior answer"}]},` +
				`{"role":"user","parts":[{"text":"continue"}]}` +
				`]}`,
		},
		{
			name:   "OpenAI Responses assistant-first history",
			format: sdktranslator.FormatOpenAIResponse,
			payload: `{"input":[` +
				`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"prior answer"}]},` +
				`{"type":"message","role":"user","content":[{"type":"input_text","text":"continue"}]}` +
				`]}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			captured := make(chan []byte, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, errRead := io.ReadAll(r.Body)
				if errRead != nil {
					t.Errorf("read request body: %v", errRead)
					return
				}
				captured <- body
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte("data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}]}}\n\n"))
			}))
			defer server.Close()

			executor := NewAntigravityExecutor(&config.Config{RequestRetry: 1})
			auth := testAntigravityAuth(server.URL)
			auth.Metadata["project_id"] = "project-1"
			result, errExecute := executor.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
				Model:   "claude-sonnet-4-6",
				Payload: []byte(tt.payload),
			}, cliproxyexecutor.Options{
				SourceFormat:   tt.format,
				ResponseFormat: tt.format,
				Stream:         true,
			})
			if errExecute != nil {
				t.Fatalf("ExecuteStream() error = %v", errExecute)
			}
			for chunk := range result.Chunks {
				if chunk.Err != nil {
					t.Fatalf("stream chunk error = %v", chunk.Err)
				}
			}

			body := <-captured
			contents := ojson.GetBytes(body, "request.contents").Array()
			if len(contents) != 2 || contents[0].Get("role").String() != "model" || contents[1].Get("role").String() != "user" {
				t.Fatalf("Claude target history changed: %s", body)
			}
			if got := contents[0].Get("parts.0.text").String(); got != "prior answer" {
				t.Fatalf("first Claude model turn = %q, want prior answer; body=%s", got, body)
			}
		})
	}
}

func TestAntigravityRequestPathsDoNotFallbackEndpoints(t *testing.T) {
	type upstreamCall struct {
		host string
		path string
	}
	routes := []struct {
		name     string
		kind     string
		model    string
		wantPath string
	}{
		{name: "generate non-stream", kind: "execute", model: "gemini-3.6-flash-high", wantPath: antigravityGeneratePath},
		{name: "Claude non-stream", kind: "execute", model: "claude-sonnet-4-6", wantPath: antigravityStreamPath},
		{name: "generate stream", kind: "stream", model: "gemini-3.6-flash-high", wantPath: antigravityStreamPath},
		{name: "count tokens", kind: "count", model: "gemini-3.6-flash-high", wantPath: antigravityCountTokensPath},
	}
	failures := []struct {
		name      string
		transport bool
	}{
		{name: "HTTP 429"},
		{name: "transport error", transport: true},
	}

	for _, route := range routes {
		for _, failure := range failures {
			t.Run(route.name+"/"+failure.name, func(t *testing.T) {
				calls := make([]upstreamCall, 0, 1)
				transportErr := errors.New("daily endpoint unavailable")
				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					calls = append(calls, upstreamCall{host: req.URL.Host, path: req.URL.Path})
					if failure.transport {
						return nil, transportErr
					}
					return &http.Response{
						StatusCode: http.StatusTooManyRequests,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED"}}`)),
					}, nil
				}))
				auth := &cliproxyauth.Auth{Metadata: map[string]any{
					"access_token": "token",
					"expired":      time.Now().Add(2 * time.Hour).Format(time.RFC3339),
					"project_id":   "project-1",
				}}
				req := cliproxyexecutor.Request{
					Model:   route.model,
					Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`),
				}
				opts := cliproxyexecutor.Options{
					SourceFormat:   sdktranslator.FormatGemini,
					ResponseFormat: sdktranslator.FormatGemini,
				}
				executor := NewAntigravityExecutor(&config.Config{})

				var errRequest error
				switch route.kind {
				case "execute":
					_, errRequest = executor.Execute(ctx, auth, req, opts)
				case "stream":
					_, errRequest = executor.ExecuteStream(ctx, auth, req, opts)
				case "count":
					_, errRequest = executor.CountTokens(ctx, auth, req, opts)
				default:
					t.Fatalf("unknown route kind %q", route.kind)
				}
				if errRequest == nil {
					t.Fatal("request error = nil, want original upstream error")
				}
				if failure.transport {
					if !errors.Is(errRequest, transportErr) {
						t.Fatalf("request error = %v, want transport error", errRequest)
					}
				} else {
					status, ok := errRequest.(interface{ StatusCode() int })
					if !ok || status.StatusCode() != http.StatusTooManyRequests {
						t.Fatalf("request error = %v, want status 429", errRequest)
					}
				}
				if len(calls) != 1 {
					t.Fatalf("upstream calls = %v, want exactly one daily endpoint request", calls)
				}
				if got, want := calls[0].host, resolveHost(antigravityBaseURLDaily); got != want {
					t.Fatalf("upstream host = %q, want %q", got, want)
				}
				if got := calls[0].path; got != route.wantPath {
					t.Fatalf("upstream path = %q, want %q", got, route.wantPath)
				}
			})
		}
	}
}

func TestAntigravityCountTokensMatchesTargetLeadingUserPolicy(t *testing.T) {
	tests := []struct {
		name      string
		model     string
		wantRoles string
	}{
		{name: "Gemini target prepends user", model: "gemini-3.6-flash-high", wantRoles: "user,model,user"},
		{name: "Claude target preserves history", model: "claude-sonnet-4-6", wantRoles: "model,user"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var upstreamBody []byte
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != antigravityCountTokensPath {
					t.Fatalf("path = %q, want %q", r.URL.Path, antigravityCountTokensPath)
				}
				body, errRead := io.ReadAll(r.Body)
				if errRead != nil {
					t.Fatalf("read countTokens body: %v", errRead)
				}
				upstreamBody = append([]byte(nil), body...)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"totalTokens":42}`))
			}))
			defer server.Close()

			executor := NewAntigravityExecutor(&config.Config{RequestRetry: 1})
			payload := []byte(`{"contents":[` +
				`{"role":"model","parts":[{"text":"prior output"}]},` +
				`{"role":"user","parts":[{"text":"continue"}]}` +
				`]}`)
			_, errCount := executor.CountTokens(context.Background(), testAntigravityAuth(server.URL), cliproxyexecutor.Request{
				Model:   tt.model,
				Payload: payload,
			}, cliproxyexecutor.Options{
				SourceFormat:   sdktranslator.FormatGemini,
				ResponseFormat: sdktranslator.FormatGemini,
			})
			if errCount != nil {
				t.Fatalf("CountTokens() error = %v", errCount)
			}

			contents := ojson.GetBytes(upstreamBody, "request.contents").Array()
			roles := make([]string, 0, len(contents))
			for _, content := range contents {
				roles = append(roles, content.Get("role").String())
			}
			if got := strings.Join(roles, ","); got != tt.wantRoles {
				t.Fatalf("countTokens roles = %q, want %q; body=%s", got, tt.wantRoles, upstreamBody)
			}
			if strings.HasPrefix(tt.wantRoles, "user,") {
				text := contents[0].Get("parts.0.text")
				if !text.Exists() || text.String() != "" {
					t.Fatalf("synthetic countTokens user missing: %s", upstreamBody)
				}
			}
		})
	}
}

func TestAntigravityExecutorCountTokensSanitizesGeminiToolHistory(t *testing.T) {
	inner := protowire.AppendTag(nil, 1, protowire.BytesType)
	inner = protowire.AppendBytes(inner, []byte{0x01, 0x0c, 0x39, 0xd6, 0xc7, 0x34})
	encoded := protowire.AppendTag(nil, 2, protowire.BytesType)
	encoded = protowire.AppendBytes(encoded, inner)
	nativeSignature := base64.StdEncoding.EncodeToString(encoded)

	var upstreamBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != antigravityCountTokensPath {
			t.Fatalf("path = %q, want %q", r.URL.Path, antigravityCountTokensPath)
		}
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Fatalf("read countTokens body: %v", errRead)
		}
		upstreamBody = append([]byte(nil), body...)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"totalTokens":42}`))
	}))
	defer server.Close()

	payload := []byte(`{"model":"gemini-3.6-flash-high","messages":[{"role":"assistant","content":[{"type":"tool_use","id":"call-1","name":"read","input":{"file":"one"},"signature":"` + nativeSignature + `"},{"type":"tool_use","id":"call-2","name":"read","input":{"file":"two"},"signature":"skip_thought_signature_validator"}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"call-2","content":"two"},{"type":"tool_result","tool_use_id":"call-1","content":"one"}]}]}`)
	exec := NewAntigravityExecutor(&config.Config{RequestRetry: 1})
	auth := testAntigravityAuth(server.URL)
	cache.ClearAntigravityCredentialSignatures()
	t.Cleanup(cache.ClearAntigravityCredentialSignatures)
	cache.RecordAntigravityCredentialSignatureContext(t.Context(), antigravitySignatureOwnershipScope(auth), nativeSignature)
	_, errCount := exec.CountTokens(t.Context(), auth, cliproxyexecutor.Request{
		Model:   "gemini-3.6-flash-high",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatClaude,
		ResponseFormat:  sdktranslator.FormatClaude,
		OriginalRequest: payload,
	})
	if errCount != nil {
		t.Fatalf("CountTokens() error = %v", errCount)
	}
	if len(upstreamBody) == 0 {
		t.Fatal("countTokens upstream body was not captured")
	}
	if got := ojson.GetBytes(upstreamBody, "request.contents.1.parts.0.thoughtSignature").String(); got != nativeSignature {
		t.Fatalf("first call signature = %q, want native signature; body=%s", got, upstreamBody)
	}
	if signature := ojson.GetBytes(upstreamBody, "request.contents.1.parts.1.thoughtSignature"); signature.Exists() {
		t.Fatalf("second sibling bypass was not removed: %s", upstreamBody)
	}
	if got := ojson.GetBytes(upstreamBody, "request.contents.2.role").String(); got != "model" {
		t.Fatalf("functionResponse role = %q, want model; body=%s", got, upstreamBody)
	}
	if got := ojson.GetBytes(upstreamBody, "request.contents.2.parts.0.functionResponse.id").String(); got != "call-1" {
		t.Fatalf("first functionResponse.id = %q, want call-1; body=%s", got, upstreamBody)
	}
	if errPairing := internalsignature.ValidateGeminiFunctionCallPairing(upstreamBody); errPairing != nil {
		t.Fatalf("countTokens tool history is invalid: %v; body=%s", errPairing, upstreamBody)
	}
}

func TestAntigravityExecutorCountTokensReconstructsCompactedClaudeToolCall(t *testing.T) {
	cache.ClearAntigravityReasoningReplayCache()
	t.Cleanup(cache.ClearAntigravityReasoningReplayCache)

	inner := protowire.AppendTag(nil, 1, protowire.BytesType)
	inner = protowire.AppendBytes(inner, []byte{0x01, 0x0c, 0x39, 0xd6, 0xc7, 0x34})
	encoded := protowire.AppendTag(nil, 2, protowire.BytesType)
	encoded = protowire.AppendBytes(encoded, inner)
	nativeSignature := base64.StdEncoding.EncodeToString(encoded)
	const nativeID = "native-count-token-call"
	const nativeArgs = `{"command":"true"}`
	var upstreamBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Fatalf("read countTokens body: %v", errRead)
		}
		upstreamBody = append([]byte(nil), body...)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"totalTokens":42}`))
	}))
	defer server.Close()

	auth := testAntigravityAuth(server.URL)
	clientID := util.GeminiClaudeToolUseID(nativeID, "Bash", nativeArgs)
	item := []byte(`{"type":"function_call_part","contentIndex":0,"partIndex":0,"targetOccurrence":0,"call_id":"` + nativeID + `","name":"Bash","args":` + nativeArgs + `,"thoughtSignature":"` + nativeSignature + `"}`)
	cache.ClearAntigravityCredentialSignatures()
	t.Cleanup(cache.ClearAntigravityCredentialSignatures)
	cache.RecordAntigravityCredentialSignatureContext(t.Context(), antigravitySignatureOwnershipScope(auth), nativeSignature)
	if !cache.CacheAntigravityReasoningReplayItems("gemini-3.6-flash-high", testAntigravityScopedReplayKey(auth, "responses:count-token-replay"), [][]byte{item}) {
		t.Fatal("failed to cache native tool provenance")
	}

	payload := []byte(`{"model":"gemini-3.6-flash-high","session_id":"count-token-replay","messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"` + clientID + `","content":"ok"}]}],"tools":[{"name":"Bash","input_schema":{"type":"object","properties":{"command":{"type":"string"}}}}]}`)
	exec := NewAntigravityExecutor(&config.Config{RequestRetry: 1})
	_, errCount := exec.CountTokens(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "gemini-3.6-flash-high",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatClaude,
		ResponseFormat:  sdktranslator.FormatClaude,
		OriginalRequest: payload,
	})
	if errCount != nil {
		t.Fatalf("CountTokens() error = %v", errCount)
	}
	if len(upstreamBody) == 0 {
		t.Fatal("countTokens upstream body was not captured")
	}
	leadingText := ojson.GetBytes(upstreamBody, "request.contents.0.parts.0.text")
	if ojson.GetBytes(upstreamBody, "request.contents.0.role").String() != "user" || !leadingText.Exists() || leadingText.String() != "" {
		t.Fatalf("synthetic leading user missing after replay insert: %s", upstreamBody)
	}
	call := ojson.GetBytes(upstreamBody, "request.contents.1.parts.0")
	if call.Get("functionCall.id").String() != nativeID || call.Get("functionCall.name").String() != "Bash" || call.Get("thoughtSignature").String() != nativeSignature {
		t.Fatalf("native function call provenance was not reconstructed: %s", upstreamBody)
	}
	response := ojson.GetBytes(upstreamBody, "request.contents.2.parts.0.functionResponse")
	if response.Get("id").String() != nativeID || response.Get("name").String() != "Bash" {
		t.Fatalf("native function response provenance was not reconstructed: %s", upstreamBody)
	}
	if strings.Contains(string(upstreamBody), clientID) {
		t.Fatalf("Claude opaque provenance ID leaked upstream: %s", upstreamBody)
	}
	if errPairing := internalsignature.ValidateGeminiFunctionCallPairing(upstreamBody); errPairing != nil {
		t.Fatalf("countTokens compacted tool history is invalid: %v; body=%s", errPairing, upstreamBody)
	}
}

func TestNormalizeAntigravityGeminiFunctionResponseRolesOrdersMixedParallelResponses(t *testing.T) {
	payload := []byte(`{"request":{"contents":[{"role":"model","parts":[{"functionCall":{"id":"call-1","name":"read","args":{"file":"one"}}},{"functionCall":{"id":"call-2","name":"read","args":{"file":"two"}}}]},{"role":"user","parts":[{"text":"results follow"},{"functionResponse":{"id":"call-2","name":"read","response":{"result":"two"}}},{"text":"continue"},{"functionResponse":{"id":"call-1","name":"read","response":{"result":"one"}}}]}]}}`)
	if errValidate := internalsignature.ValidateGeminiFunctionCallPairing(payload); errValidate != nil {
		t.Fatalf("ID-matched permuted input should pass pairing validation: %v", errValidate)
	}
	output := normalizeAntigravityGeminiFunctionResponseRoles(payload)
	if got := ojson.GetBytes(output, "request.contents.1.role").String(); got != "user" {
		t.Fatalf("mixed functionResponse/user content role = %q, want user; output=%s", got, output)
	}
	parts := ojson.GetBytes(output, "request.contents.1.parts").Array()
	if len(parts) != 4 {
		t.Fatalf("mixed response parts = %d, want 4; output=%s", len(parts), output)
	}
	if got := parts[0].Get("functionResponse.id").String(); got != "call-1" {
		t.Fatalf("first functionResponse.id = %q, want call-1; output=%s", got, output)
	}
	if got := parts[1].Get("functionResponse.id").String(); got != "call-2" {
		t.Fatalf("second functionResponse.id = %q, want call-2; output=%s", got, output)
	}
	if got := parts[2].Get("text").String(); got != "results follow" {
		t.Fatalf("first trailing text = %q; output=%s", got, output)
	}
	if got := parts[3].Get("text").String(); got != "continue" {
		t.Fatalf("second trailing text = %q; output=%s", got, output)
	}
	if errValidate := internalsignature.ValidateGeminiFunctionCallPairing(output); errValidate != nil {
		t.Fatalf("normalized mixed parallel responses are invalid: %v; output=%s", errValidate, output)
	}
}

func TestNormalizeAntigravityGeminiFunctionResponseRolesOrdersParallelResponses(t *testing.T) {
	payload := []byte(`{"request":{"contents":[{"role":"model","parts":[{"functionCall":{"id":"call-1","name":"read","args":{"file":"one"}}},{"functionCall":{"id":"call-2","name":"read","args":{"file":"two"}}}]},{"role":" Model ","parts":[{"functionResponse":{"id":"call-2","name":"read","response":{"result":"two"}}},{"functionResponse":{"id":"call-1","name":"read","response":{"result":"one"}}}]}]}}`)
	output := normalizeAntigravityGeminiFunctionResponseRoles(payload)
	if got := ojson.GetBytes(output, "request.contents.1.role").String(); got != "model" {
		t.Fatalf("functionResponse role = %q, want model; output=%s", got, output)
	}
	if got := ojson.GetBytes(output, "request.contents.1.parts.0.functionResponse.id").String(); got != "call-1" {
		t.Fatalf("first functionResponse.id = %q, want call-1; output=%s", got, output)
	}
	if got := ojson.GetBytes(output, "request.contents.1.parts.1.functionResponse.id").String(); got != "call-2" {
		t.Fatalf("second functionResponse.id = %q, want call-2; output=%s", got, output)
	}
	if errValidate := internalsignature.ValidateGeminiFunctionCallPairing(output); errValidate != nil {
		t.Fatalf("normalized parallel responses are invalid: %v; output=%s", errValidate, output)
	}
}

func TestNormalizeAntigravityGeminiFunctionResponseRolesDoesNotCrossEmptyContentBoundary(t *testing.T) {
	for _, boundary := range []string{
		`{"role":"user","parts":[]}`,
		`{"role":"user"}`,
		`{"role":"user","parts":null}`,
	} {
		payload := []byte(`{"request":{"contents":[{"role":"model","parts":[{"functionCall":{"id":"call-1","name":"read","args":{}}},{"functionCall":{"id":"call-2","name":"read","args":{}}}]},` + boundary + `,{"role":"user","parts":[{"functionResponse":{"id":"call-2","name":"read","response":{"result":"two"}}},{"functionResponse":{"id":"call-1","name":"read","response":{"result":"one"}}}]}]}}`)
		output := normalizeAntigravityGeminiFunctionResponseRoles(payload)
		if got := ojson.GetBytes(output, "request.contents.2.role").String(); got != "model" {
			t.Fatalf("pure functionResponse role = %q, want model; output=%s", got, output)
		}
		if got := ojson.GetBytes(output, "request.contents.2.parts.0.functionResponse.id").String(); got != "call-2" {
			t.Fatalf("response crossed content boundary %s and was reordered: first id=%q; output=%s", boundary, got, output)
		}
		if errValidate := internalsignature.ValidateGeminiFunctionCallPairing(output); errValidate == nil {
			t.Fatalf("responses crossing content boundary %s were accepted: %s", boundary, output)
		}
	}
}

func TestNormalizeAntigravityGeminiFunctionResponseRolesIgnoresNullAndNonObjectToolFields(t *testing.T) {
	t.Run("plain user turn with null functionResponse preserves user role", func(t *testing.T) {
		payload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hello","functionResponse":null}]}]}}`)
		output := normalizeAntigravityGeminiFunctionResponseRoles(payload)
		if got := ojson.GetBytes(output, "request.contents.0.role").String(); got != "user" {
			t.Fatalf("user turn role = %q, want user; output=%s", got, output)
		}
		if !bytes.Equal(output, payload) {
			t.Fatalf("expected payload unchanged, got=%s", output)
		}
	})

	t.Run("intervening user turn with null functionResponse survives replay and pairing validation", func(t *testing.T) {
		payload := []byte(`{"request":{"contents":[{"role":"model","parts":[{"functionCall":{"id":"call_1","name":"get_weather","args":{"city":"Tokyo"}}}]},{"role":"user","parts":[{"text":"hello","functionResponse":null}]},{"role":"user","parts":[{"functionResponse":{"id":"call_1","name":"get_weather","response":{"temp":20}}}]}]}}`)
		doc := ojson.NewDoc(payload)
		sanitizeAntigravityGeminiRequestSignaturesDoc("gemini-3.6-flash-high", doc)
		if _, _, errReplay := prepareAntigravityGeminiReasoningReplayPayloadDoc(
			context.Background(),
			"gemini-3.6-flash-high",
			cliproxyexecutor.Request{},
			cliproxyexecutor.Options{},
			doc,
		); errReplay != nil {
			t.Fatalf("prepareAntigravityGeminiReasoningReplayPayloadDoc() unexpected error: %v; payload=%s", errReplay, doc.Bytes())
		}
		output := doc.Bytes()
		if got := ojson.GetBytes(output, "request.contents.1.role").String(); got != "user" {
			t.Fatalf("intervening user turn role = %q, want user; output=%s", got, output)
		}
		if errValidate := internalsignature.ValidateGeminiFunctionCallPairing(output); errValidate != nil {
			t.Fatalf("ValidateGeminiFunctionCallPairing() error = %v; output=%s", errValidate, output)
		}
	})

	t.Run("null functionCall does not shadow sibling functionResponse or pollute pending calls", func(t *testing.T) {
		payload := []byte(`{"request":{"contents":[{"role":"model","parts":[{"text":"calling","functionCall":null},{"functionCall":{"id":"call-1","name":"read","args":{}}},{"functionCall":{"id":"call-2","name":"write","args":{}}}]},{"role":"user","parts":[{"functionCall":null,"functionResponse":{"id":"call-2","name":"write","response":{"ok":2}}},{"functionCall":null,"functionResponse":{"id":"call-1","name":"read","response":{"ok":1}}}]}]}}`)
		output := normalizeAntigravityGeminiFunctionResponseRoles(payload)
		if got := ojson.GetBytes(output, "request.contents.1.role").String(); got != "model" {
			t.Fatalf("pure functionResponse role = %q, want model; output=%s", got, output)
		}
		if got := ojson.GetBytes(output, "request.contents.1.parts.0.functionResponse.id").String(); got != "call-1" {
			t.Fatalf("first response id = %q, want call-1; output=%s", got, output)
		}
		if got := ojson.GetBytes(output, "request.contents.1.parts.1.functionResponse.id").String(); got != "call-2" {
			t.Fatalf("second response id = %q, want call-2; output=%s", got, output)
		}
		if errValidate := internalsignature.ValidateGeminiFunctionCallPairing(output); errValidate != nil {
			t.Fatalf("ValidateGeminiFunctionCallPairing() error = %v; output=%s", errValidate, output)
		}
	})

	t.Run("null functionCall on text part in mixed response turn does not block response reordering", func(t *testing.T) {
		payload := []byte(`{"request":{"contents":[{"role":"model","parts":[{"functionCall":{"id":"call-1","name":"read","args":{}}},{"functionCall":{"id":"call-2","name":"write","args":{}}}]},{"role":"user","parts":[{"text":"note","functionCall":null},{"functionResponse":{"id":"call-2","name":"write","response":{"ok":2}}},{"functionResponse":{"id":"call-1","name":"read","response":{"ok":1}}}]}]}}`)
		output := normalizeAntigravityGeminiFunctionResponseRoles(payload)
		if got := ojson.GetBytes(output, "request.contents.1.role").String(); got != "user" {
			t.Fatalf("mixed turn role = %q, want user; output=%s", got, output)
		}
		if got := ojson.GetBytes(output, "request.contents.1.parts.0.functionResponse.id").String(); got != "call-1" {
			t.Fatalf("first response id = %q, want call-1; output=%s", got, output)
		}
		if got := ojson.GetBytes(output, "request.contents.1.parts.1.functionResponse.id").String(); got != "call-2" {
			t.Fatalf("second response id = %q, want call-2; output=%s", got, output)
		}
		if got := ojson.GetBytes(output, "request.contents.1.parts.2.text").String(); got != "note" {
			t.Fatalf("trailing text part = %q, want note; output=%s", got, output)
		}
	})

	t.Run("non-object functionResponse field does not rewrite user role to model", func(t *testing.T) {
		payload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hello","functionResponse":"invalid"}]}]}}`)
		output := normalizeAntigravityGeminiFunctionResponseRoles(payload)
		if got := ojson.GetBytes(output, "request.contents.0.role").String(); got != "user" {
			t.Fatalf("user turn role = %q, want user; output=%s", got, output)
		}
		if !bytes.Equal(output, payload) {
			t.Fatalf("expected payload unchanged, got=%s", output)
		}
	})
}

func TestNormalizeAntigravityGeminiFunctionResponseRolesHandlesSnakeCaseToolParts(t *testing.T) {
	t.Run("snake_case name repair reordering and role normalization pass pairing validation", func(t *testing.T) {
		payload := []byte(`{"request":{"contents":[{"role":"model","parts":[{"function_call":{"id":"call_1","name":"get_weather","args":{"city":"Tokyo"}}},{"function_call":{"id":"call_2","name":"read_file","args":{"path":"README.md"}}}]},{"role":"user","parts":[{"function_response":{"id":"call_2","name":"","response":{"ok":true}}},{"function_response":{"id":"call_1","name":"unknown","response":{"temp":20}}}]}]}}`)
		doc := ojson.NewDoc(payload)
		sanitizeAntigravityGeminiRequestSignaturesDoc("gemini-3.6-flash-high", doc)
		if _, _, errReplay := prepareAntigravityGeminiReasoningReplayPayloadDoc(
			context.Background(),
			"gemini-3.6-flash-high",
			cliproxyexecutor.Request{},
			cliproxyexecutor.Options{},
			doc,
		); errReplay != nil {
			t.Fatalf("prepareAntigravityGeminiReasoningReplayPayloadDoc() unexpected error: %v; payload=%s", errReplay, doc.Bytes())
		}
		output := doc.Bytes()
		if got := ojson.GetBytes(output, "request.contents.1.role").String(); got != "model" {
			t.Fatalf("snake_case function_response role = %q, want model; output=%s", got, output)
		}
		if got := ojson.GetBytes(output, "request.contents.1.parts.0.function_response.id").String(); got != "call_1" {
			t.Fatalf("first snake_case response id = %q, want call_1; output=%s", got, output)
		}
		if got := ojson.GetBytes(output, "request.contents.1.parts.0.function_response.name").String(); got != "get_weather" {
			t.Fatalf("first snake_case response name = %q, want get_weather; output=%s", got, output)
		}
		if ojson.GetBytes(output, "request.contents.1.parts.0.functionResponse").Exists() {
			t.Fatalf("repaired snake_case part must not synthesize camelCase functionResponse key: %s", output)
		}
		if got := ojson.GetBytes(output, "request.contents.1.parts.1.function_response.id").String(); got != "call_2" {
			t.Fatalf("second snake_case response id = %q, want call_2; output=%s", got, output)
		}
		if got := ojson.GetBytes(output, "request.contents.1.parts.1.function_response.name").String(); got != "read_file" {
			t.Fatalf("second snake_case response name = %q, want read_file; output=%s", got, output)
		}
		if errValidate := internalsignature.ValidateGeminiFunctionCallPairing(output); errValidate != nil {
			t.Fatalf("ValidateGeminiFunctionCallPairing() error = %v; output=%s", errValidate, output)
		}
		if again := normalizeAntigravityGeminiFunctionResponseRoles(output); !bytes.Equal(again, output) {
			t.Fatalf("snake_case normalization is not idempotent: again=%s output=%s", again, output)
		}
	})

	t.Run("mixed camelCase and snake_case turns pair and preserve non-response user parts", func(t *testing.T) {
		payload := []byte(`{"request":{"contents":[{"role":"model","parts":[{"functionCall":{"id":"call_1","name":"get_weather","args":{}}},{"function_call":{"id":"call_2","name":"read_file","args":{}}}]},{"role":"user","parts":[{"text":"note"},{"functionResponse":{"id":"call_2","name":"unknown","response":{"ok":2}}},{"function_response":{"id":"call_1","name":"unknown","response":{"ok":1}}}]}]}}`)
		output := normalizeAntigravityGeminiFunctionResponseRoles(payload)
		if got := ojson.GetBytes(output, "request.contents.1.role").String(); got != "user" {
			t.Fatalf("mixed response+text turn role = %q, want user; output=%s", got, output)
		}
		if got := ojson.GetBytes(output, "request.contents.1.parts.0.function_response.id").String(); got != "call_1" {
			t.Fatalf("parts[0].function_response.id = %q, want call_1; output=%s", got, output)
		}
		if got := ojson.GetBytes(output, "request.contents.1.parts.0.function_response.name").String(); got != "get_weather" {
			t.Fatalf("parts[0].function_response.name = %q, want get_weather; output=%s", got, output)
		}
		if got := ojson.GetBytes(output, "request.contents.1.parts.1.functionResponse.id").String(); got != "call_2" {
			t.Fatalf("parts[1].functionResponse.id = %q, want call_2; output=%s", got, output)
		}
		if got := ojson.GetBytes(output, "request.contents.1.parts.1.functionResponse.name").String(); got != "read_file" {
			t.Fatalf("parts[1].functionResponse.name = %q, want read_file; output=%s", got, output)
		}
		if got := ojson.GetBytes(output, "request.contents.1.parts.2.text").String(); got != "note" {
			t.Fatalf("parts[2].text = %q, want note; output=%s", got, output)
		}
		if errValidate := internalsignature.ValidateGeminiFunctionCallPairing(output); errValidate != nil {
			t.Fatalf("ValidateGeminiFunctionCallPairing() error = %v; output=%s", errValidate, output)
		}
	})
}

func TestRepairAntigravityGeminiFunctionResponseNamesHandlesSnakeCaseAndNullShadowing(t *testing.T) {
	payload := []byte(`{"request":{"contents":[{"role":"model","parts":[{"functionCall":null,"function_call":{"id":"call_1","name":"get_weather","args":{}}}]},{"role":"user","parts":[{"functionResponse":null,"function_response":{"id":"call_1","name":"unknown","response":{"ok":true}}}]}]}}`)
	output := repairAntigravityGeminiFunctionResponseNames(payload)
	if got := ojson.GetBytes(output, "request.contents.1.parts.0.function_response.name").String(); got != "get_weather" {
		t.Fatalf("function_response.name = %q, want get_weather; output=%s", got, output)
	}
	if got := ojson.GetBytes(output, "request.contents.1.parts.0.functionResponse"); got.Type != ojson.Null {
		t.Fatalf("functionResponse should remain null, got type=%v raw=%s; output=%s", got.Type, got.Raw, output)
	}
	if again := repairAntigravityGeminiFunctionResponseNames(output); !bytes.Equal(again, output) {
		t.Fatalf("repair is not idempotent: again=%s output=%s", again, output)
	}
}

func TestAntigravityExecutor_GeminiTargetPreservesGeminiThinkingCarrier(t *testing.T) {
	inner := protowire.AppendTag(nil, 1, protowire.BytesType)
	inner = protowire.AppendBytes(inner, []byte{0x01, 0x0c, 0x39, 0xd6, 0xc7, 0x34})
	encoded := protowire.AppendTag(nil, 2, protowire.BytesType)
	encoded = protowire.AppendBytes(encoded, inner)
	validSignature := base64.StdEncoding.EncodeToString(encoded)
	payload := []byte(`{"messages":[{"role":"assistant","content":[{"type":"text","text":"answer"},{"type":"thinking","thinking":"","signature":"` + validSignature + `"},{"type":"thinking","thinking":"","signature":"invalid"}]}]}`)

	output, err := validateAntigravityRequestSignatures(context.Background(), "gemini-3.6-flash-high", sdktranslator.FormatClaude, payload)
	if err != nil {
		t.Fatalf("validateAntigravityRequestSignatures() error = %v", err)
	}
	content := ojson.GetBytes(output, "messages.0.content").Array()
	if len(content) != 2 {
		t.Fatalf("content length = %d, want text plus valid Gemini carrier: %s", len(content), output)
	}
	if got := content[1].Get("signature").String(); got != validSignature {
		t.Fatalf("preserved signature = %q, want Gemini carrier", got)
	}
}

func TestAntigravityExecutor_StrictBypassStripsInvalidSignature(t *testing.T) {
	previousCache := cache.SignatureCacheEnabled()
	previousStrict := cache.SignatureBypassStrictMode()
	cache.SetSignatureCacheEnabled(false)
	cache.SetSignatureBypassStrictMode(true)
	t.Cleanup(func() {
		cache.SetSignatureCacheEnabled(previousCache)
		cache.SetSignatureBypassStrictMode(previousStrict)
	})

	payload := invalidClaudeThinkingPayload()
	from := sdktranslator.FromString("claude")

	output, err := validateAntigravityRequestSignatures(context.Background(), "claude-sonnet-4-5-thinking", from, payload)
	if err != nil {
		t.Fatalf("strict bypass should strip invalid signatures instead of rejecting request: %v", err)
	}
	parts := ojson.GetBytes(output, "messages.0.content").Array()
	if len(parts) != 1 {
		t.Fatalf("content length = %d, want 1 after invalid thinking strip: %s", len(parts), output)
	}
	if got := parts[0].Get("type").String(); got != "text" {
		t.Fatalf("remaining part type = %q, want text: %s", got, output)
	}
}

func TestAntigravityExecutor_StrictBypassLogsStrippedInvalidSignature(t *testing.T) {
	previousCache := cache.SignatureCacheEnabled()
	previousStrict := cache.SignatureBypassStrictMode()
	cache.SetSignatureCacheEnabled(false)
	cache.SetSignatureBypassStrictMode(true)
	t.Cleanup(func() {
		cache.SetSignatureCacheEnabled(previousCache)
		cache.SetSignatureBypassStrictMode(previousStrict)
	})

	hook := newSignatureDebugHook(t)
	rawSignature := testFakeClaudeSignature()
	payload := []byte(`{
		"model": "claude-sonnet-4-5-thinking",
		"messages": [
			{
				"role": "assistant",
				"content": [
					{"type": "thinking", "thinking": "bad", "signature": "` + rawSignature + `"},
					{"type": "text", "text": "hello"}
				]
			}
		]
	}`)
	from := sdktranslator.FromString("claude")

	if _, err := validateAntigravityRequestSignatures(context.Background(), "claude-sonnet-4-5-thinking", from, payload); err != nil {
		t.Fatalf("strict bypass should strip invalid signatures instead of rejecting request: %v", err)
	}

	found := false
	for _, entry := range hook.AllEntries() {
		if entry.Level != log.DebugLevel {
			continue
		}
		if entry.Data["component"] != "signature_sanitizer" ||
			entry.Data["executor"] != "antigravity" ||
			entry.Data["action"] != "drop_thinking_blocks" ||
			entry.Data["stage"] != "strict_bypass" {
			continue
		}
		if entry.Data["count"] != 1 {
			t.Fatalf("debug drop count = %v, want 1", entry.Data["count"])
		}
		found = true
	}
	if !found {
		t.Fatal("expected debug log for stripped Antigravity Claude thinking signature")
	}
	assertSignatureDebugDoesNotLeak(t, hook, rawSignature)
}

func TestClaudeExecutor_LogsSanitizedClaudeUpstreamSignatures(t *testing.T) {
	hook := newSignatureDebugHook(t)
	rawSignature := "skip_thought_signature_validator"
	body := []byte(`{
		"model": "claude-sonnet-4-5",
		"messages": [
			{
				"role": "assistant",
				"content": [
					{"type": "thinking", "thinking": "bad", "signature": "` + rawSignature + `"},
					{"type": "text", "text": "hello"},
					{"type": "tool_use", "id": "call_123", "name": "get_weather", "input": {}, "signature": "` + rawSignature + `"}
				]
			}
		]
	}`)

	output := sanitizeClaudeMessagesForClaudeUpstreamWithDebug(context.Background(), body, "claude-sonnet-4-5")
	parts := ojson.GetBytes(output, "messages.0.content").Array()
	if len(parts) != 2 {
		t.Fatalf("content length = %d, want 2 after invalid thinking strip: %s", len(parts), output)
	}
	if parts[1].Get("signature").Exists() {
		t.Fatalf("tool_use signature should be removed before Claude upstream: %s", output)
	}

	found := false
	for _, entry := range hook.AllEntries() {
		if entry.Level != log.DebugLevel {
			continue
		}
		if entry.Data["component"] != "signature_sanitizer" ||
			entry.Data["executor"] != "claude" ||
			entry.Data["action"] != "sanitize_claude_messages" {
			continue
		}
		if entry.Data["dropped_blocks"] != 1 {
			t.Fatalf("dropped_blocks = %v, want 1", entry.Data["dropped_blocks"])
		}
		if entry.Data["dropped_signatures"] != 1 {
			t.Fatalf("dropped_signatures = %v, want 1", entry.Data["dropped_signatures"])
		}
		found = true
	}
	if !found {
		t.Fatal("expected debug log for Claude upstream signature sanitization")
	}
	assertSignatureDebugDoesNotLeak(t, hook, rawSignature)
}

func TestAntigravityExecutor_NonStrictBypassSkipsPrecheck(t *testing.T) {
	previousCache := cache.SignatureCacheEnabled()
	previousStrict := cache.SignatureBypassStrictMode()
	cache.SetSignatureCacheEnabled(false)
	cache.SetSignatureBypassStrictMode(false)
	t.Cleanup(func() {
		cache.SetSignatureCacheEnabled(previousCache)
		cache.SetSignatureBypassStrictMode(previousStrict)
	})

	payload := invalidClaudeThinkingPayload()
	from := sdktranslator.FromString("claude")

	_, err := validateAntigravityRequestSignatures(context.Background(), "claude-sonnet-4-5-thinking", from, payload)
	if err != nil {
		t.Fatalf("non-strict bypass should skip precheck, got: %v", err)
	}
}

func TestAntigravityExecutor_CacheModeSkipsPrecheck(t *testing.T) {
	previous := cache.SignatureCacheEnabled()
	cache.SetSignatureCacheEnabled(true)
	t.Cleanup(func() {
		cache.SetSignatureCacheEnabled(previous)
	})

	payload := invalidClaudeThinkingPayload()
	from := sdktranslator.FromString("claude")

	_, err := validateAntigravityRequestSignatures(context.Background(), "claude-sonnet-4-5-thinking", from, payload)
	if err != nil {
		t.Fatalf("cache mode should skip precheck, got: %v", err)
	}
}

func TestAntigravityExecutorCountTokensStripsStatefulFields(t *testing.T) {
	var upstreamBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != antigravityCountTokensPath {
			t.Fatalf("path = %q, want %q", r.URL.Path, antigravityCountTokensPath)
		}
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Fatalf("read countTokens body: %v", errRead)
		}
		upstreamBody = append([]byte(nil), body...)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"totalTokens":42}`))
	}))
	defer server.Close()

	payload := []byte(`{"contents":[{"role":"user","parts":[{"text":"hello"}]}],"toolConfig":{"functionCallingConfig":{"mode":"AUTO"}},"labels":{"source":"ide"},"sessionId":"session-123"}`)
	exec := NewAntigravityExecutor(&config.Config{RequestRetry: 1})
	_, errCount := exec.CountTokens(context.Background(), testAntigravityAuth(server.URL), cliproxyexecutor.Request{
		Model:   "gemini-3.6-flash-high",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatGemini,
		ResponseFormat: sdktranslator.FormatGemini,
	})
	if errCount != nil {
		t.Fatalf("CountTokens() error = %v", errCount)
	}
	if len(upstreamBody) == 0 {
		t.Fatal("countTokens upstream body was not captured")
	}
	if ojson.GetBytes(upstreamBody, "request.toolConfig").Exists() {
		t.Fatalf("upstream countTokens body retained request.toolConfig: %s", upstreamBody)
	}
	if ojson.GetBytes(upstreamBody, "request.labels").Exists() {
		t.Fatalf("upstream countTokens body retained request.labels: %s", upstreamBody)
	}
	if ojson.GetBytes(upstreamBody, "request.sessionId").Exists() {
		t.Fatalf("upstream countTokens body retained request.sessionId: %s", upstreamBody)
	}
}
