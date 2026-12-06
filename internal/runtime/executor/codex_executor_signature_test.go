package executor

import (
	"context"
	"github.com/MoeForge/moego/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func validCodexReasoningEncryptedContentForTest() string {
	payload := make([]byte, 1+8+16+16+32)
	payload[0] = 0x80
	for i := 9; i < len(payload); i++ {
		payload[i] = byte(i)
	}
	return base64.RawURLEncoding.EncodeToString(payload)
}

func newCodexSignatureTestAuth(serverURL string) *cliproxyauth.Auth {
	return &cliproxyauth.Auth{Attributes: map[string]string{
		"base_url": serverURL,
		"api_key":  "test",
	}}
}

func TestCodexExecutorDropsInvalidReasoningEncryptedContentFromFinalRequest(t *testing.T) {
	validEncryptedContent := validCodexReasoningEncryptedContentForTest()
	var gotBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Fatalf("read body: %v", errRead)
		}
		gotBody = body
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"created_at\":0,\"status\":\"completed\",\"background\":false,\"error\":null}}\n\n"))
	}))
	defer server.Close()

	executor := NewCodexExecutor(&config.Config{})
	_, err := executor.Execute(context.Background(), newCodexSignatureTestAuth(server.URL), cliproxyexecutor.Request{
		Model: "gpt-5.4",
		Payload: []byte(`{"model":"gpt-5.4","input":[` +
			`{"id":"rs_bad","type":"reasoning","encrypted_content":"gAAAAABqFTIa\u2026abc","summary":[]},` +
			`{"id":"rs_non_string","type":"reasoning","encrypted_content":123,"summary":[]},` +
			`{"id":"rs_good","type":"reasoning","encrypted_content":"` + validEncryptedContent + `","summary":[]},` +
			`{"role":"user","content":"hello","encrypted_content":"leave-message-alone"}` +
			`]}`),
	}, cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FromString("openai-response"),
		Stream:       false,
	})
	if err != nil {
		t.Fatalf("Execute error: %v", err)
	}

	if ojson.GetBytes(gotBody, "input.0.encrypted_content").Exists() {
		t.Fatalf("invalid reasoning encrypted_content exists, want removed; body=%s", string(gotBody))
	}
	if ojson.GetBytes(gotBody, "input.0.id").Exists() {
		t.Fatalf("invalid reasoning id should be stripped under store=false default; body=%s", string(gotBody))
	}
	if ojson.GetBytes(gotBody, "input.1.encrypted_content").Exists() {
		t.Fatalf("non-string reasoning encrypted_content exists, want removed; body=%s", string(gotBody))
	}
	if ojson.GetBytes(gotBody, "input.1.id").Exists() {
		t.Fatalf("non-string reasoning id should be stripped under store=false default; body=%s", string(gotBody))
	}
	if got := ojson.GetBytes(gotBody, "input.2.encrypted_content").String(); got != validEncryptedContent {
		t.Fatalf("valid reasoning encrypted_content = %q, want preserved", got)
	}
	if got := ojson.GetBytes(gotBody, "input.3.encrypted_content").String(); got != "leave-message-alone" {
		t.Fatalf("non-reasoning encrypted_content = %q, want untouched", got)
	}
}

func TestCodexExecutorExecuteStreamDropsInvalidReasoningEncryptedContentFromFinalRequest(t *testing.T) {
	var gotBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Fatalf("read body: %v", errRead)
		}
		gotBody = body
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"created_at\":0,\"status\":\"completed\",\"background\":false,\"error\":null}}\n\n"))
	}))
	defer server.Close()

	executor := NewCodexExecutor(&config.Config{})
	result, err := executor.ExecuteStream(context.Background(), newCodexSignatureTestAuth(server.URL), cliproxyexecutor.Request{
		Model:   "gpt-5.4",
		Payload: []byte(`{"model":"gpt-5.4","stream":true,"input":[{"id":"rs_bad","type":"reasoning","encrypted_content":"bad","summary":[]}]}`),
	}, cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FromString("openai-response"),
		Stream:       true,
	})
	if err != nil {
		t.Fatalf("ExecuteStream error: %v", err)
	}
	for range result.Chunks {
	}
	if ojson.GetBytes(gotBody, "input.0.encrypted_content").Exists() {
		t.Fatalf("invalid stream reasoning encrypted_content exists, want removed; body=%s", string(gotBody))
	}
}

func TestCodexExecutorCompactDropsInvalidReasoningEncryptedContentFromFinalRequest(t *testing.T) {
	var gotBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Fatalf("read body: %v", errRead)
		}
		gotBody = body
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp_1","object":"response.compaction","usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}`))
	}))
	defer server.Close()

	executor := NewCodexExecutor(&config.Config{})
	_, err := executor.Execute(context.Background(), newCodexSignatureTestAuth(server.URL), cliproxyexecutor.Request{
		Model:   "gpt-5.4",
		Payload: []byte(`{"model":"gpt-5.4","input":[{"id":"rs_bad","type":"reasoning","encrypted_content":"bad","summary":[]}]}`),
	}, cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FromString("openai-response"),
		Alt:          "responses/compact",
		Stream:       false,
	})
	if err != nil {
		t.Fatalf("Execute compact error: %v", err)
	}
	if ojson.GetBytes(gotBody, "input.0.encrypted_content").Exists() {
		t.Fatalf("invalid compact reasoning encrypted_content exists, want removed; body=%s", string(gotBody))
	}
}

func TestCodexExecutorPreservesReasoningTextForCompatModelInResponsesRequest(t *testing.T) {
	var gotBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Fatalf("read body: %v", errRead)
		}
		gotBody = body
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"created_at\":0,\"status\":\"completed\",\"background\":false,\"error\":null}}\n\n"))
	}))
	defer server.Close()

	cfg := &config.Config{
		CodexKey: []config.CodexKey{
			{
				APIKey:  "test-api-key",
				BaseURL: server.URL,
				Models: []config.CodexModel{
					{
						Name:     "DeepSeek-V4.1-Flash",
						Alias:    "deepseek-v4.1-flash",
						IsCompat: true,
					},
				},
			},
		},
	}
	executor := NewCodexExecutor(cfg)
	auth := &cliproxyauth.Auth{
		Provider: "codex",
		Attributes: map[string]string{
			"base_url": server.URL,
			"api_key":  "test-api-key",
		},
	}

	payload := []byte(`{"model":"deepseek-v4.1-flash","input":[` +
		`{"id":"rs_prev_turn","type":"reasoning","summary":[],"content":[{"type":"reasoning_text","text":"DeepSeek reasoning CoT step 1"}]},` +
		`{"id":"call_1","type":"function_call","name":"tool_1","arguments":"{}"},` +
		`{"id":"output_1","type":"function_call_output","call_id":"call_1","output":"tool result"}` +
		`]}`)

	_, err := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "deepseek-v4.1-flash",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FromString("openai-response"),
		Stream:       false,
	})
	if err != nil {
		t.Fatalf("Execute error: %v", err)
	}

	reasoningItem := ojson.GetBytes(gotBody, "input.0")
	if !reasoningItem.Exists() || reasoningItem.Get("type").String() != "reasoning" {
		t.Fatalf("expected reasoning item at input.0, got: %s", string(gotBody))
	}
	content := reasoningItem.Get("content")
	if !content.Exists() || !content.IsArray() || len(content.Array()) == 0 {
		t.Fatalf("expected reasoning.content to be preserved for is-compat model, but content was wiped: %s", string(gotBody))
	}
	if gotText := reasoningItem.Get("content.0.text").String(); gotText != "DeepSeek reasoning CoT step 1" {
		t.Fatalf("expected reasoning_text to be %q, got %q; body=%s", "DeepSeek reasoning CoT step 1", gotText, string(gotBody))
	}
}

func TestCodexExecutorExecuteStreamPreservesReasoningTextForCompatModelInResponsesRequest(t *testing.T) {
	var gotBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Fatalf("read body: %v", errRead)
		}
		gotBody = body
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"created_at\":0,\"status\":\"completed\",\"background\":false,\"error\":null}}\n\n"))
	}))
	defer server.Close()

	cfg := &config.Config{
		CodexKey: []config.CodexKey{
			{
				APIKey:  "test-api-key",
				BaseURL: server.URL,
				Models: []config.CodexModel{
					{
						Name:     "DeepSeek-V4.1-Flash",
						Alias:    "deepseek-v4.1-flash",
						IsCompat: true,
					},
				},
			},
		},
	}
	executor := NewCodexExecutor(cfg)
	auth := &cliproxyauth.Auth{
		Provider: "codex",
		Attributes: map[string]string{
			"base_url": server.URL,
			"api_key":  "test-api-key",
		},
	}

	payload := []byte(`{"model":"deepseek-v4.1-flash","stream":true,"input":[` +
		`{"id":"rs_prev_turn","type":"reasoning","summary":[],"content":[{"type":"reasoning_text","text":"DeepSeek streaming CoT step 1"}]},` +
		`{"id":"call_1","type":"function_call","name":"tool_1","arguments":"{}"}` +
		`]}`)

	streamResult, err := executor.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "deepseek-v4.1-flash",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FromString("openai-response"),
		Stream:       true,
	})
	if err != nil {
		t.Fatalf("ExecuteStream error: %v", err)
	}
	for range streamResult.Chunks {
	}

	reasoningItem := ojson.GetBytes(gotBody, "input.0")
	if !reasoningItem.Exists() || reasoningItem.Get("type").String() != "reasoning" {
		t.Fatalf("expected reasoning item at input.0, got: %s", string(gotBody))
	}
	content := reasoningItem.Get("content")
	if !content.Exists() || !content.IsArray() || len(content.Array()) == 0 {
		t.Fatalf("expected reasoning.content to be preserved for is-compat streaming model, but content was wiped: %s", string(gotBody))
	}
	if gotText := reasoningItem.Get("content.0.text").String(); gotText != "DeepSeek streaming CoT step 1" {
		t.Fatalf("expected reasoning_text to be %q, got %q; body=%s", "DeepSeek streaming CoT step 1", gotText, string(gotBody))
	}
}

func TestCodexExecutorCompactPreservesReasoningTextForCompatModelInResponsesRequest(t *testing.T) {
	var gotBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Fatalf("read body: %v", errRead)
		}
		gotBody = body
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp_1","object":"response.compaction","usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}`))
	}))
	defer server.Close()

	cfg := &config.Config{
		CodexKey: []config.CodexKey{
			{
				APIKey:  "test-api-key",
				BaseURL: server.URL,
				Models: []config.CodexModel{
					{
						Name:     "DeepSeek-V4.1-Flash",
						Alias:    "deepseek-v4.1-flash",
						IsCompat: true,
					},
				},
			},
		},
	}
	executor := NewCodexExecutor(cfg)
	auth := &cliproxyauth.Auth{
		Provider: "codex",
		Attributes: map[string]string{
			"base_url": server.URL,
			"api_key":  "test-api-key",
		},
	}

	payload := []byte(`{"model":"deepseek-v4.1-flash","input":[` +
		`{"id":"rs_prev_turn","type":"reasoning","summary":[],"content":[{"type":"reasoning_text","text":"DeepSeek compact CoT step 1"}]},` +
		`{"id":"call_1","type":"function_call","name":"tool_1","arguments":"{}"}` +
		`]}`)

	_, err := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "deepseek-v4.1-flash",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FromString("openai-response"),
		Alt:          "responses/compact",
		Stream:       false,
	})
	if err != nil {
		t.Fatalf("Execute compact error: %v", err)
	}

	reasoningItem := ojson.GetBytes(gotBody, "input.0")
	if !reasoningItem.Exists() || reasoningItem.Get("type").String() != "reasoning" {
		t.Fatalf("expected reasoning item at input.0, got: %s", string(gotBody))
	}
	content := reasoningItem.Get("content")
	if !content.Exists() || !content.IsArray() || len(content.Array()) == 0 {
		t.Fatalf("expected reasoning.content to be preserved for is-compat compact model, but content was wiped: %s", string(gotBody))
	}
	if gotText := reasoningItem.Get("content.0.text").String(); gotText != "DeepSeek compact CoT step 1" {
		t.Fatalf("expected reasoning_text to be %q, got %q; body=%s", "DeepSeek compact CoT step 1", gotText, string(gotBody))
	}
}

func TestCodexExecutorHonorsAuthoritativeResolvedModelInfoIsCompatFalse(t *testing.T) {
	var gotBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Fatalf("read body: %v", errRead)
		}
		gotBody = body
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"created_at\":0,\"status\":\"completed\",\"background\":false,\"error\":null}}\n\n"))
	}))
	defer server.Close()

	cfg := &config.Config{
		CodexKey: []config.CodexKey{
			{
				APIKey:  "test-api-key",
				BaseURL: server.URL,
				Models: []config.CodexModel{
					{
						Name:     "gpt-5.4",
						Alias:    "gpt-5.4-alias",
						IsCompat: true, // Config says compat, but runtime metadata binds explicit false
					},
				},
			},
		},
	}
	executor := NewCodexExecutor(cfg)
	auth := &cliproxyauth.Auth{
		Provider: "codex",
		Attributes: map[string]string{
			"base_url": server.URL,
			"api_key":  "test-api-key",
		},
	}

	payload := []byte(`{"model":"gpt-5.4","input":[` +
		`{"id":"rs_native","type":"reasoning","summary":[],"content":[{"type":"reasoning_text","text":"should be promoted and cleared"}]}` +
		`]}`)

	_, err := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "gpt-5.4",
		Payload: payload,
		Metadata: map[string]any{
			"cliproxy.resolved_api_key_model_info": &registry.ModelInfo{IsCompat: false},
		},
	}, cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FromString("openai-response"),
		Stream:       false,
	})
	if err != nil {
		t.Fatalf("Execute error: %v", err)
	}

	content := ojson.GetBytes(gotBody, "input.0.content")
	if !content.Exists() || !content.IsArray() || len(content.Array()) != 0 {
		t.Fatalf("content should be cleared to [] when authoritative IsCompat is false; body=%s", string(gotBody))
	}
	if gotSummary := ojson.GetBytes(gotBody, "input.0.summary.0.text").String(); gotSummary != "should be promoted and cleared" {
		t.Fatalf("summary should have promoted reasoning_text; body=%s", string(gotBody))
	}
}

func TestCodexExecutorDisambiguatesConfigIndex(t *testing.T) {
	var gotBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Fatalf("read body: %v", errRead)
		}
		gotBody = body
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"created_at\":0,\"status\":\"completed\",\"background\":false,\"error\":null}}\n\n"))
	}))
	defer server.Close()

	cfg := &config.Config{
		CodexKey: []config.CodexKey{
			{
				APIKey:  "shared-key",
				BaseURL: server.URL,
				Models: []config.CodexModel{
					{Name: "model-a", IsCompat: false},
				},
			},
			{
				APIKey:  "shared-key",
				BaseURL: server.URL,
				Models: []config.CodexModel{
					{Name: "model-a", IsCompat: true},
				},
			},
		},
	}
	executor := NewCodexExecutor(cfg)

	// Auth pointing to index 1 (IsCompat: true)
	authCompat := &cliproxyauth.Auth{
		Provider: "codex",
		Attributes: map[string]string{
			cliproxyauth.AttributeAuthKind:    cliproxyauth.AuthKindAPIKey,
			cliproxyauth.AttributeConfigIndex: "1",
			"base_url":                        server.URL,
			"api_key":                         "shared-key",
		},
		Metadata: map[string]any{
			"auth_source": cliproxyauth.AuthSourceConfig,
		},
	}

	payload := []byte(`{"model":"model-a","input":[` +
		`{"id":"rs_1","type":"reasoning","summary":[],"content":[{"type":"reasoning_text","text":"keep me"}]}` +
		`]}`)

	_, err := executor.Execute(context.Background(), authCompat, cliproxyexecutor.Request{
		Model:   "model-a",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FromString("openai-response"),
		Stream:       false,
	})
	if err != nil {
		t.Fatalf("Execute error: %v", err)
	}

	content := ojson.GetBytes(gotBody, "input.0.content")
	if !content.Exists() || !content.IsArray() || len(content.Array()) == 0 {
		t.Fatalf("expected index 1 (IsCompat:true) to preserve content; body=%s", string(gotBody))
	}
	if gotText := content.Get("0.text").String(); gotText != "keep me" {
		t.Fatalf("content text = %q, want keep me", gotText)
	}
}

func TestCodexExecutorExecuteStreamKeepsUpstreamIDsOverTheLimitForCompatModel(t *testing.T) {
	// Synthetic provider-issued item IDs with the same opaque turn/call suffix.
	const (
		toolReasoningID = "tco_00000000-0000-4000-8000-000000000001_call-00000000-0000-4000-8000-000000000002"
		customToolID    = "ctc_00000000-0000-4000-8000-000000000001_call-00000000-0000-4000-8000-000000000002"
	)
	for _, isCompat := range []bool{true, false} {
		var gotBody []byte
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, errRead := io.ReadAll(r.Body)
			if errRead != nil {
				t.Fatalf("read body: %v", errRead)
			}
			gotBody = body
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"created_at\":0,\"status\":\"completed\",\"background\":false,\"error\":null}}\n\n"))
		}))

		cfg := &config.Config{
			CodexKey: []config.CodexKey{{
				APIKey:  "test-api-key",
				BaseURL: server.URL,
				Models:  []config.CodexModel{{Name: "grok-4.6", Alias: "grok-4.6", IsCompat: isCompat}},
			}},
		}
		executor := NewCodexExecutor(cfg)
		auth := &cliproxyauth.Auth{
			Provider:   "codex",
			Attributes: map[string]string{"base_url": server.URL, "api_key": "test-api-key"},
		}
		payload := []byte(`{"model":"grok-4.6","stream":true,"store":false,"input":[` +
			`{"type":"reasoning","id":"` + toolReasoningID + `","summary":[],"encrypted_content":"xai-opaque-ciphertext"},` +
			`{"type":"custom_tool_call","id":"` + customToolID + `","call_id":"xs_call-1","name":"x_keyword_search","input":"{}"},` +
			`{"role":"user","content":[{"type":"input_text","text":"again"}]}` +
			`]}`)

		streamResult, err := executor.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "grok-4.6",
			Payload: payload,
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FromString("openai-response"), Stream: true})
		if err != nil {
			t.Fatalf("isCompat=%v: ExecuteStream error: %v", isCompat, err)
		}
		for range streamResult.Chunks {
		}
		server.Close()

		input := ojson.GetBytes(gotBody, "input").Array()
		if isCompat {
			if len(input) != 3 || input[0].Get("id").String() != toolReasoningID ||
				input[0].Get("encrypted_content").String() != "xai-opaque-ciphertext" ||
				input[1].Get("id").String() != customToolID {
				t.Fatalf("compat model: xAI-issued IDs not replayed verbatim: %s", gotBody)
			}
			continue
		}
		// Without compat: the foreign ciphertext and the overlong reasoning ID go, and the
		// custom tool call's ID is shortened to the Codex limit, as before.
		if len(input) != 3 || input[0].Get("encrypted_content").Exists() || input[0].Get("id").Exists() {
			t.Fatalf("non-compat model: reasoning not stripped as before: %s", gotBody)
		}
		if id := input[1].Get("id").String(); len([]rune(id)) != 64 || id == customToolID {
			t.Fatalf("non-compat model: custom tool call ID = %q, want it shortened to 64 runes", id)
		}
	}
}
