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
	internalcache "github.com/router-for-me/CLIProxyAPI/v8/internal/cache"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	internalsignature "github.com/router-for-me/CLIProxyAPI/v8/internal/signature"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// testVertexBareTinkSignature mirrors the Vertex AI serve-path shape: a TINK
// prefix byte, a four-byte key id and filler ciphertext, with no protobuf
// wrapper. Synthetic only; no provider payload is embedded.
func testVertexBareTinkSignature() string {
	payload := []byte{0x01, 0x8f, 0x3d, 0x6b, 0x5f}
	for len(payload) < 405 {
		payload = append(payload, byte(0xA0+len(payload)%0x20))
	}
	return base64.StdEncoding.EncodeToString(payload)
}

func vertexBareTinkGeminiHistory(sig string) []byte {
	return []byte(`{"contents":[` +
		`{"role":"user","parts":[{"text":"list"}]},` +
		`{"role":"model","parts":[{"functionCall":{"name":"list_dir","args":{"path":"."}},"thoughtSignature":"` + sig + `"}]},` +
		`{"role":"user","parts":[{"functionResponse":{"name":"list_dir","response":{"files":[]}}}]}],` +
		`"tools":[{"functionDeclarations":[{"name":"list_dir","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}]}]}`)
}

const vertexBareTinkTestOKResponse = `{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1,"totalTokenCount":2}}`

func TestGeminiExecutorReplacesVertexBareTinkSignature(t *testing.T) {
	sig := testVertexBareTinkSignature()
	var upstreamBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read request body: %v", err)
		}
		upstreamBody = body
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(vertexBareTinkTestOKResponse))
	}))
	defer server.Close()

	exec := NewGeminiExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "test-key", "base_url": server.URL}}
	req := cliproxyexecutor.Request{Model: "gemini-3.1-pro-preview", Payload: vertexBareTinkGeminiHistory(sig)}
	if _, err := exec.Execute(context.Background(), auth, req, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini}); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}

	contents := ojson.GetBytes(upstreamBody, "contents").Array()
	found := false
	for _, content := range contents {
		for _, part := range content.Get("parts").Array() {
			if !part.Get("functionCall").Exists() {
				continue
			}
			found = true
			if got := part.Get("thoughtSignature").String(); got != internalsignature.GeminiSkipThoughtSignatureValidator {
				t.Fatalf("functionCall signature = %q, want bypass sentinel; body=%s", got, upstreamBody)
			}
		}
	}
	if !found {
		t.Fatalf("functionCall missing from upstream body: %s", upstreamBody)
	}
}

func TestAntigravityExecutorReplacesVertexBareTinkSignature(t *testing.T) {
	sig := testVertexBareTinkSignature()
	var upstreamBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read request body: %v", err)
		}
		upstreamBody = body
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"response":` + vertexBareTinkTestOKResponse + `}`))
	}))
	defer server.Close()

	exec := NewAntigravityExecutor(&config.Config{RequestRetry: 1})
	auth := testAntigravityAuth(server.URL)
	auth.Metadata["project_id"] = "project-1"
	req := cliproxyexecutor.Request{Model: "gemini-3.6-flash-high", Payload: vertexBareTinkGeminiHistory(sig)}
	_, errExec := exec.Execute(context.Background(), auth, req, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatGemini,
		ResponseFormat:  sdktranslator.FormatGemini,
		OriginalRequest: req.Payload,
	})
	if len(upstreamBody) == 0 {
		t.Fatalf("upstream body was not captured; Execute error = %v", errExec)
	}
	if bytes.Contains(upstreamBody, []byte(sig)) {
		t.Fatalf("Vertex bare-Tink signature leaked to Antigravity upstream: %s", upstreamBody)
	}
	if !bytes.Contains(upstreamBody, []byte(internalsignature.GeminiSkipThoughtSignatureValidator)) {
		t.Fatalf("bypass sentinel missing from Antigravity upstream: %s", upstreamBody)
	}
}

func TestAntigravityExecutorPreservesOwnedBareTinkSignatures(t *testing.T) {
	internalcache.ClearAntigravityCredentialSignatures()
	t.Cleanup(internalcache.ClearAntigravityCredentialSignatures)

	funcSig := testVertexBareTinkSignature()
	textPayload := []byte{0x01, 0x8f, 0x3d, 0x6b, 0x5f}
	for len(textPayload) < 405 {
		textPayload = append(textPayload, byte(0xB0+len(textPayload)%0x20))
	}
	textSig := base64.StdEncoding.EncodeToString(textPayload)

	history := []byte(`{"contents":[` +
		`{"role":"user","parts":[{"text":"list"}]},` +
		`{"role":"model","parts":[{"functionCall":{"name":"list_dir","args":{"path":"."}},"thoughtSignature":"` + funcSig + `"}]},` +
		`{"role":"user","parts":[{"functionResponse":{"name":"list_dir","response":{"files":[]}}}]},` +
		`{"role":"model","parts":[{"text":"done","thoughtSignature":"` + textSig + `"}]},` +
		`{"role":"user","parts":[{"text":"next"}]}],` +
		`"tools":[{"functionDeclarations":[{"name":"list_dir","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}]}]}`)

	assertPreserved := func(t *testing.T, body []byte) {
		t.Helper()
		var gotFuncSig, gotTextSig string
		for _, content := range ojson.GetBytes(body, "request.contents").Array() {
			for _, part := range content.Get("parts").Array() {
				if part.Get("functionCall").Exists() {
					gotFuncSig = part.Get("thoughtSignature").String()
				}
				if part.Get("text").String() == "done" {
					gotTextSig = part.Get("thoughtSignature").String()
				}
			}
		}
		if gotFuncSig != funcSig {
			t.Fatalf("functionCall thoughtSignature = %q, want %q; body=%s", gotFuncSig, funcSig, body)
		}
		if gotTextSig != textSig {
			t.Fatalf("text part thoughtSignature = %q, want %q; body=%s", gotTextSig, textSig, body)
		}
	}

	t.Run("execute", func(t *testing.T) {
		var upstreamBody []byte
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Fatalf("read request body: %v", err)
			}
			upstreamBody = body
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"response":` + vertexBareTinkTestOKResponse + `}`))
		}))
		defer server.Close()

		exec := NewAntigravityExecutor(&config.Config{RequestRetry: 1})
		auth := testAntigravityAuth(server.URL)
		auth.Metadata["project_id"] = "project-1"
		scope := antigravitySignatureOwnershipScope(auth)
		internalcache.RecordAntigravityCredentialSignatureContext(t.Context(), scope, funcSig)
		internalcache.RecordAntigravityCredentialSignatureContext(t.Context(), scope, textSig)

		req := cliproxyexecutor.Request{Model: "gemini-4-neon-high", Payload: history}
		if _, errExec := exec.Execute(context.Background(), auth, req, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatGemini,
			ResponseFormat:  sdktranslator.FormatGemini,
			OriginalRequest: req.Payload,
		}); errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}
		assertPreserved(t, upstreamBody)
	})

	t.Run("execute_stream", func(t *testing.T) {
		var upstreamBody []byte
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Fatalf("read request body: %v", err)
			}
			upstreamBody = body
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"response\":" + vertexBareTinkTestOKResponse + "}\n\n"))
		}))
		defer server.Close()

		exec := NewAntigravityExecutor(&config.Config{RequestRetry: 1})
		auth := testAntigravityAuth(server.URL)
		auth.Metadata["project_id"] = "project-1"
		scope := antigravitySignatureOwnershipScope(auth)
		internalcache.RecordAntigravityCredentialSignatureContext(t.Context(), scope, funcSig)
		internalcache.RecordAntigravityCredentialSignatureContext(t.Context(), scope, textSig)

		req := cliproxyexecutor.Request{Model: "gemini-4-neon-high", Payload: history}
		streamRes, errStream := exec.ExecuteStream(context.Background(), auth, req, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatGemini,
			ResponseFormat:  sdktranslator.FormatGemini,
			OriginalRequest: req.Payload,
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		for chunk := range streamRes.Chunks {
			if chunk.Err != nil {
				t.Fatalf("stream chunk error = %v", chunk.Err)
			}
		}
		assertPreserved(t, upstreamBody)
	})

	t.Run("count_tokens", func(t *testing.T) {
		var upstreamBody []byte
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, errRead := io.ReadAll(r.Body)
			if errRead != nil {
				t.Fatalf("read request body: %v", errRead)
			}
			upstreamBody = body
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"totalTokens":42}`))
		}))
		defer server.Close()

		exec := NewAntigravityExecutor(&config.Config{RequestRetry: 1})
		auth := testAntigravityAuth(server.URL)
		auth.Metadata["project_id"] = "project-1"
		scope := antigravitySignatureOwnershipScope(auth)
		internalcache.RecordAntigravityCredentialSignatureContext(t.Context(), scope, funcSig)
		internalcache.RecordAntigravityCredentialSignatureContext(t.Context(), scope, textSig)

		req := cliproxyexecutor.Request{Model: "gemini-4-neon-high", Payload: history}
		if _, errCount := exec.CountTokens(context.Background(), auth, req, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatGemini,
			ResponseFormat:  sdktranslator.FormatGemini,
			OriginalRequest: req.Payload,
		}); errCount != nil {
			t.Fatalf("CountTokens() error = %v", errCount)
		}
		assertPreserved(t, upstreamBody)
	})

	t.Run("foreign_account_bare_tink_scrubbed", func(t *testing.T) {
		internalcache.ClearAntigravityCredentialSignatures()

		var upstreamBody []byte
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, errRead := io.ReadAll(r.Body)
			if errRead != nil {
				t.Fatalf("read request body: %v", errRead)
			}
			upstreamBody = body
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"response":` + vertexBareTinkTestOKResponse + `}`))
		}))
		defer server.Close()

		exec := NewAntigravityExecutor(&config.Config{RequestRetry: 1})
		ownerAuth := testAntigravityAuth(server.URL)
		ownerAuth.ID = "owner-account"
		ownerAuth.Metadata["project_id"] = "project-owner"
		ownerScope := antigravitySignatureOwnershipScope(ownerAuth)
		internalcache.RecordAntigravityCredentialSignatureContext(t.Context(), ownerScope, funcSig)
		internalcache.RecordAntigravityCredentialSignatureContext(t.Context(), ownerScope, textSig)

		otherAuth := testAntigravityAuth(server.URL)
		otherAuth.ID = "other-account"
		otherAuth.Metadata["access_token"] = "other-token"
		otherAuth.Metadata["project_id"] = "project-other"

		req := cliproxyexecutor.Request{Model: "gemini-4-neon-high", Payload: history}
		if _, errExec := exec.Execute(context.Background(), otherAuth, req, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatGemini,
			ResponseFormat:  sdktranslator.FormatGemini,
			OriginalRequest: req.Payload,
		}); errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}

		var gotFuncSig, gotTextSig string
		for _, content := range ojson.GetBytes(upstreamBody, "request.contents").Array() {
			for _, part := range content.Get("parts").Array() {
				if part.Get("functionCall").Exists() {
					gotFuncSig = part.Get("thoughtSignature").String()
				}
				if part.Get("text").String() == "done" {
					gotTextSig = part.Get("thoughtSignature").String()
				}
			}
		}
		if gotFuncSig != internalsignature.GeminiSkipThoughtSignatureValidator {
			t.Fatalf("foreign functionCall thoughtSignature = %q, want bypass sentinel; body=%s", gotFuncSig, upstreamBody)
		}
		if gotTextSig != "" {
			t.Fatalf("foreign text part thoughtSignature = %q, want stripped; body=%s", gotTextSig, upstreamBody)
		}
	})
}

func TestGeminiVertexSanitizePreservesBareTinkSignature(t *testing.T) {
	sig := testVertexBareTinkSignature()
	out := internalsignature.SanitizeGeminiRequestThoughtSignatures(vertexBareTinkGeminiHistory(sig), "contents")
	if got := ojson.GetBytes(out, "contents.1.parts.0.thoughtSignature").String(); got != sig {
		t.Fatalf("Vertex path signature = %q, want original bare-Tink value", got)
	}
}

func TestGeminiExecutorAllowVertexSignaturesPreservesBareTink(t *testing.T) {
	sig := testVertexBareTinkSignature()

	newServer := func(t *testing.T, captured *[]byte) *httptest.Server {
		t.Helper()
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, errRead := io.ReadAll(r.Body)
			if errRead != nil {
				t.Errorf("read request body: %v", errRead)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			*captured = append([]byte(nil), body...)
			switch {
			case bytes.Contains([]byte(r.URL.Path), []byte("streamGenerateContent")):
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte("data: " + vertexBareTinkTestOKResponse + "\n\n"))
			case bytes.Contains([]byte(r.URL.Path), []byte("countTokens")):
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"totalTokens": 42}`))
			case bytes.Contains([]byte(r.URL.Path), []byte("/interactions")):
				if ojson.GetBytes(body, "stream").Bool() {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = w.Write([]byte("data: {\"event_type\":\"interaction.complete\",\"interaction\":{\"id\":\"inter_1\",\"status\":\"completed\",\"outputs\":[{\"type\":\"text\",\"text\":\"ok\"}]}}\n\n"))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"inter_1","status":"completed","outputs":[{"type":"text","text":"ok"}]}`))
			default:
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(vertexBareTinkTestOKResponse))
			}
		}))
	}

	assertFunctionCallSig := func(t *testing.T, body []byte, want string) {
		t.Helper()
		contents := ojson.GetBytes(body, "contents").Array()
		found := false
		for _, content := range contents {
			for _, part := range content.Get("parts").Array() {
				if !part.Get("functionCall").Exists() {
					continue
				}
				found = true
				if got := part.Get("thoughtSignature").String(); got != want {
					t.Fatalf("functionCall thoughtSignature = %q, want %q; body=%s", got, want, body)
				}
			}
		}
		if !found {
			t.Fatalf("functionCall missing from upstream body: %s", body)
		}
	}

	t.Run("execute_gemini_history", func(t *testing.T) {
		var captured []byte
		server := newServer(t, &captured)
		defer server.Close()

		exec := NewGeminiExecutor(&config.Config{})
		auth := &cliproxyauth.Auth{Attributes: map[string]string{
			"api_key":                 "test-key",
			"base_url":                server.URL,
			"allow_vertex_signatures": "true",
		}}
		req := cliproxyexecutor.Request{Model: "gemini-3.1-pro-preview", Payload: vertexBareTinkGeminiHistory(sig)}
		if _, errExec := exec.Execute(context.Background(), auth, req, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini}); errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}
		assertFunctionCallSig(t, captured, sig)
	})

	t.Run("execute_stream_claude_carrier", func(t *testing.T) {
		var captured []byte
		server := newServer(t, &captured)
		defer server.Close()

		exec := NewGeminiExecutor(&config.Config{})
		auth := &cliproxyauth.Auth{Attributes: map[string]string{
			"api_key":                 "test-key",
			"base_url":                server.URL,
			"allow_vertex_signatures": "true",
		}}
		doc := ojson.NewDocString(`{"model":"gemini-3.1-pro-preview","max_tokens":1024,"tools":[{"name":"list_dir","description":"list","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}}],"messages":[{"role":"user","content":"list"},{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":""},{"type":"tool_use","id":"call_1","name":"list_dir","input":{"path":"."}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1","content":"ok"}]}]}`)
		_ = doc.Set("messages.1.content.0.signature", sig)
		req := cliproxyexecutor.Request{Model: "gemini-3.1-pro-preview", Payload: doc.Bytes()}
		streamRes, errStream := exec.ExecuteStream(context.Background(), auth, req, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		for chunk := range streamRes.Chunks {
			if chunk.Err != nil {
				t.Fatalf("stream chunk error = %v", chunk.Err)
			}
		}
		assertFunctionCallSig(t, captured, sig)
	})

	t.Run("count_tokens", func(t *testing.T) {
		var captured []byte
		server := newServer(t, &captured)
		defer server.Close()

		exec := NewGeminiExecutor(&config.Config{})
		auth := &cliproxyauth.Auth{Attributes: map[string]string{
			"api_key":                 "test-key",
			"base_url":                server.URL,
			"allow_vertex_signatures": "true",
		}}
		req := cliproxyexecutor.Request{Model: "gemini-3.1-pro-preview", Payload: vertexBareTinkGeminiHistory(sig)}
		if _, errCount := exec.CountTokens(context.Background(), auth, req, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini}); errCount != nil {
			t.Fatalf("CountTokens() error = %v", errCount)
		}
		assertFunctionCallSig(t, captured, sig)
	})

	t.Run("foreign_claude_signature_still_replaced_when_enabled", func(t *testing.T) {
		var captured []byte
		server := newServer(t, &captured)
		defer server.Close()

		exec := NewGeminiExecutor(&config.Config{})
		auth := &cliproxyauth.Auth{Attributes: map[string]string{
			"api_key":                 "test-key",
			"base_url":                server.URL,
			"allow_vertex_signatures": "true",
		}}
		req := cliproxyexecutor.Request{Model: "gemini-3.1-pro-preview", Payload: vertexBareTinkGeminiHistory(testClaudeCAISSample)}
		if _, errExec := exec.Execute(context.Background(), auth, req, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini}); errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}
		assertFunctionCallSig(t, captured, internalsignature.GeminiSkipThoughtSignatureValidator)
	})

	t.Run("explicit_false_replaces_bare_tink", func(t *testing.T) {
		var captured []byte
		server := newServer(t, &captured)
		defer server.Close()

		exec := NewGeminiExecutor(&config.Config{})
		auth := &cliproxyauth.Auth{Attributes: map[string]string{
			"api_key":                 "test-key",
			"base_url":                server.URL,
			"allow_vertex_signatures": "false",
		}}
		req := cliproxyexecutor.Request{Model: "gemini-3.1-pro-preview", Payload: vertexBareTinkGeminiHistory(sig)}
		if _, errExec := exec.Execute(context.Background(), auth, req, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini}); errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}
		assertFunctionCallSig(t, captured, internalsignature.GeminiSkipThoughtSignatureValidator)
	})

	t.Run("post_replay_preserves_bare_tink_when_enabled", func(t *testing.T) {
		internalcache.ClearAntigravityReasoningReplayCache()
		t.Cleanup(internalcache.ClearAntigravityReasoningReplayCache)

		const model = "gemini-3.8-flash"
		asymOpts := cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatOpenAIResponse,
			ResponseFormat: sdktranslator.FormatOpenAIResponse,
			Headers:        http.Header{"X-Session-Id": []string{"sess-gemini-allow-vertex-replay"}},
		}
		turn1 := []byte(`{"contents":[{"role":"user","parts":[{"text":"Call get_weather"}]}]}`)
		doc1 := ojson.NewDoc(turn1)
		scope1, replayReq1, _, errPrepare1 := prepareGeminiTopLevelReasoningReplayPayloadDoc(
			context.Background(),
			model,
			cliproxyexecutor.Request{Model: model, Payload: turn1},
			asymOpts,
			doc1,
		)
		if errPrepare1 != nil || !scope1.valid() {
			t.Fatalf("prepare turn 1: scope=%+v err=%v", scope1, errPrepare1)
		}
		vertexResp := []byte(`{"candidates":[{"content":{"role":"model","parts":[{"thoughtSignature":"`)
		vertexResp = append(vertexResp, []byte(sig)...)
		vertexResp = append(vertexResp, []byte(`","functionCall":{"name":"get_weather","args":{"city":"Tokyo"},"id":"call_tink"}}]},"finishReason":"STOP"}]}`)...)
		cacheAntigravityReasoningReplayFromResponse(context.Background(), scope1, replayReq1, vertexResp)

		turn2 := []byte(`{"contents":[{"role":"user","parts":[{"text":"Call get_weather"}]},{"role":"model","parts":[{"thoughtSignature":"skip_thought_signature_validator","functionCall":{"name":"get_weather","args":{"city":"Tokyo"},"id":"call_tink"}}]},{"role":"user","parts":[{"functionResponse":{"name":"get_weather","id":"call_tink","response":{"result":"clear"}}}]}]}`)
		doc2 := ojson.NewDoc(turn2)
		_, _, changed2, errPrepare2 := prepareGeminiTopLevelReasoningReplayPayloadDoc(
			context.Background(),
			model,
			cliproxyexecutor.Request{Model: model, Payload: turn2},
			asymOpts,
			doc2,
		)
		if errPrepare2 != nil || !changed2 {
			t.Fatalf("prepare turn 2: changed=%v err=%v", changed2, errPrepare2)
		}
		auth := &cliproxyauth.Auth{Attributes: map[string]string{"allow_vertex_signatures": "true"}}
		sanitizeGeminiThoughtSignaturesDoc(auth, doc2, "contents")
		if got := doc2.Get("contents.1.parts.0.thoughtSignature").String(); got != sig {
			t.Fatalf("post-replay sanitized signature = %q, want %q", got, sig)
		}
	})

	t.Run("interactions_preserves_bare_tink_only_when_enabled", func(t *testing.T) {
		for _, allow := range []bool{false, true} {
			for _, stream := range []bool{false, true} {
				var captured []byte
				server := newServer(t, &captured)
				exec := NewGeminiExecutor(&config.Config{})
				attrs := map[string]string{
					"api_key":  "test-key",
					"base_url": server.URL,
				}
				if allow {
					attrs["allow_vertex_signatures"] = "true"
				}
				auth := &cliproxyauth.Auth{
					Provider:   "gemini-interactions",
					Attributes: attrs,
				}
				payload := []byte(`{"model":"gemini-3.1-pro-preview","input":[{"type":"thought","signature":"` + sig + `"},{"type":"text","text":"next"}]}`)
				req := cliproxyexecutor.Request{Model: "gemini-3.1-pro-preview", Payload: payload}
				opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatInteractions}
				if stream {
					streamRes, errStream := exec.ExecuteStream(context.Background(), auth, req, opts)
					if errStream != nil {
						server.Close()
						t.Fatalf("allow=%v stream=true ExecuteStream() error = %v", allow, errStream)
					}
					for chunk := range streamRes.Chunks {
						if chunk.Err != nil {
							server.Close()
							t.Fatalf("allow=%v stream=true chunk error = %v", allow, chunk.Err)
						}
					}
				} else {
					if _, errExec := exec.Execute(context.Background(), auth, req, opts); errExec != nil {
						server.Close()
						t.Fatalf("allow=%v stream=false Execute() error = %v", allow, errExec)
					}
				}
				server.Close()

				gotSig := ojson.GetBytes(captured, "input.0.signature").String()
				if allow {
					if gotSig != sig {
						t.Fatalf("allow=true stream=%v input.0.signature = %q, want %q; body=%s", stream, gotSig, sig, captured)
					}
				} else {
					if bytes.Contains(captured, []byte(sig)) {
						t.Fatalf("allow=false stream=%v leaked bare-Tink signature; body=%s", stream, captured)
					}
				}
			}
		}
	})
}
