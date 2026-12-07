package executor

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/cache"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	internalsignature "github.com/router-for-me/CLIProxyAPI/v8/internal/signature"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/signature/signaturetest"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestAntigravityFailoverScrubsForeignThoughtSignatures(t *testing.T) {
	foreignSig := issue4959GeminiThoughtSignature()
	sentinel := internalsignature.GeminiSkipThoughtSignatureValidator

	multiTurnPayload := func() []byte {
		return []byte(`{
			"request": {
				"sessionId": "sess-failover-scrub",
				"contents": [
					{"role": "user", "parts": [{"text": "turn 1"}]},
					{"role": "model", "parts": [{"text": "answer 1", "thoughtSignature": "` + foreignSig + `"}]},
					{"role": "user", "parts": [{"text": "call tools"}]},
					{"role": "model", "parts": [
						{"text": "thinking...", "thought": true, "thoughtSignature": "` + foreignSig + `"},
						{"functionCall": {"id": "call-1", "name": "read", "args": {"path": "/a"}}, "thoughtSignature": "` + foreignSig + `"},
						{"functionCall": {"id": "call-2", "name": "read", "args": {"path": "/b"}}, "thoughtSignature": "` + foreignSig + `"}
					]},
					{"role": "user", "parts": [
						{"functionResponse": {"id": "call-1", "name": "read", "response": {"ok": true}}},
						{"functionResponse": {"id": "call-2", "name": "read", "response": {"ok": true}}}
					]},
					{"role": "model", "parts": [
						{"functionCall": {"id": "call-3", "name": "write", "args": {"path": "/c"}}, "thoughtSignature": "` + sentinel + `"}
					]},
					{"role": "user", "parts": [
						{"functionResponse": {"id": "call-3", "name": "write", "response": {"ok": true}}}
					]}
				]
			}
		}`)
	}

	t.Run("direct doc scrubber removes foreign signatures and injects bypass sentinel on first functionCall", func(t *testing.T) {
		doc := ojson.NewDoc(multiTurnPayload())
		helps.ScrubForeignAntigravityThoughtSignaturesDoc(doc)
		out := doc.String()

		if strings.Contains(out, foreignSig) {
			t.Fatalf("scrubbed payload still contains foreign thoughtSignature: %s", out)
		}
		if doc.Get("request.contents.1.parts.0.thoughtSignature").Exists() {
			t.Fatalf("plain model text turn retained foreign thoughtSignature: %s", out)
		}
		if doc.Get("request.contents.3.parts.0.thoughtSignature").Exists() {
			t.Fatalf("thought part retained foreign thoughtSignature: %s", out)
		}
		if got := doc.Get("request.contents.3.parts.1.thoughtSignature").String(); got != sentinel {
			t.Fatalf("first functionCall thoughtSignature = %q, want %q; body=%s", got, sentinel, out)
		}
		if doc.Get("request.contents.3.parts.2.thoughtSignature").Exists() {
			t.Fatalf("second parallel functionCall should not retain foreign thoughtSignature: %s", out)
		}
		if got := doc.Get("request.contents.5.parts.0.thoughtSignature").String(); got != sentinel {
			t.Fatalf("existing bypass sentinel was altered: got %q, want %q", got, sentinel)
		}
	})

	t.Run("ExecuteStream scrubs foreign signatures on cross-account failover and preserves same-account", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			failover  bool
			authID    string
			projectID string
		}{
			{name: "same_account", failover: false, authID: "auth-account-a", projectID: "project-account-a"},
			{name: "cross_account_failover", failover: true, authID: "auth-account-b-stream", projectID: "project-account-b"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var capturedBody []byte
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					body, errRead := io.ReadAll(r.Body)
					if errRead != nil {
						t.Errorf("read request body: %v", errRead)
						return
					}
					capturedBody = body
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = w.Write([]byte("data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}]}}\n\n"))
				}))
				defer server.Close()

				exec := NewAntigravityExecutor(&config.Config{})
				auth := testAntigravityAuth(server.URL)
				auth.ID = tc.authID
				auth.Metadata["project_id"] = tc.projectID
				if !tc.failover {
					cache.ClearAntigravityCredentialSignatures()
					t.Cleanup(cache.ClearAntigravityCredentialSignatures)
					cache.RecordAntigravityCredentialSignatureContext(t.Context(), antigravitySignatureOwnershipScope(auth), foreignSig)
				}
				meta := map[string]any{}
				if tc.failover {
					meta[cliproxyexecutor.CrossAccountFailoverMetadataKey] = true
				}
				payload := multiTurnPayload()
				stream, errStream := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
					Model:   "gemini-4-carbon-high",
					Payload: payload,
				}, cliproxyexecutor.Options{
					SourceFormat:    sdktranslator.FormatAntigravity,
					ResponseFormat:  sdktranslator.FormatAntigravity,
					Stream:          true,
					OriginalRequest: payload,
					Metadata:        meta,
				})
				if errStream != nil {
					t.Fatalf("ExecuteStream() error = %v", errStream)
				}
				for chunk := range stream.Chunks {
					if chunk.Err != nil {
						t.Fatalf("stream chunk error = %v", chunk.Err)
					}
				}
				if len(capturedBody) == 0 {
					t.Fatal("upstream body not captured")
				}

				if tc.failover {
					if strings.Contains(string(capturedBody), foreignSig) {
						t.Fatalf("failover stream leaked foreign thoughtSignature upstream: %s", capturedBody)
					}
					if got := ojson.GetBytes(capturedBody, "request.contents.3.parts.1.thoughtSignature").String(); got != sentinel {
						t.Fatalf("failover first functionCall thoughtSignature = %q, want %q; body=%s", got, sentinel, capturedBody)
					}
					if got := ojson.GetBytes(capturedBody, "request.contents.5.parts.0.thoughtSignature").String(); got != sentinel {
						t.Fatalf("failover existing bypass sentinel = %q, want %q", got, sentinel)
					}
				} else {
					if got := ojson.GetBytes(capturedBody, "request.contents.1.parts.0.thoughtSignature").String(); got != foreignSig {
						t.Fatalf("same-account text thoughtSignature = %q, want %q", got, foreignSig)
					}
					if got := ojson.GetBytes(capturedBody, "request.contents.3.parts.1.thoughtSignature").String(); got != foreignSig {
						t.Fatalf("same-account functionCall thoughtSignature = %q, want %q", got, foreignSig)
					}
					if got := ojson.GetBytes(capturedBody, "request.contents.5.parts.0.thoughtSignature").String(); got != sentinel {
						t.Fatalf("same-account existing bypass sentinel = %q, want %q", got, sentinel)
					}
				}
			})
		}
	})

	t.Run("Execute non-stream scrubs foreign signatures on cross-account failover", func(t *testing.T) {
		var capturedBody []byte
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, errRead := io.ReadAll(r.Body)
			if errRead != nil {
				t.Errorf("read request body: %v", errRead)
				return
			}
			capturedBody = body
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}}`))
		}))
		defer server.Close()

		exec := NewAntigravityExecutor(&config.Config{})
		auth := testAntigravityAuth(server.URL)
		auth.ID = "auth-account-b-exec"
		auth.Metadata["project_id"] = "project-account-b"
		payload := multiTurnPayload()
		_, errExec := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: payload,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			ResponseFormat:  sdktranslator.FormatAntigravity,
			Stream:          false,
			OriginalRequest: payload,
			Metadata: map[string]any{
				cliproxyexecutor.CrossAccountFailoverMetadataKey: true,
			},
		})
		if errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}
		if strings.Contains(string(capturedBody), foreignSig) {
			t.Fatalf("failover Execute leaked foreign thoughtSignature upstream: %s", capturedBody)
		}
		if got := ojson.GetBytes(capturedBody, "request.contents.3.parts.1.thoughtSignature").String(); got != sentinel {
			t.Fatalf("failover Execute first functionCall thoughtSignature = %q, want %q", got, sentinel)
		}
	})
}

func TestAntigravityFailoverScrubsAliasesNestedAndDuplicateKeys(t *testing.T) {
	foreignSig := issue4959GeminiThoughtSignature()
	sentinel := internalsignature.GeminiSkipThoughtSignatureValidator

	// Construct payload with foreign Tink signatures smuggled through:
	//   - extra_content.google.thought_signature (with non-empty sibling key)
	//   - snake_case thought_signature
	//   - nested functionCall.thought_signature
	//   - duplicate JSON thoughtSignature keys (sentinel + foreign in both orders)
	payload := []byte(`{
		"request": {
			"sessionId": "sess-alias-dup-scrub",
			"contents": [
				{"role": "user", "parts": [{"text": "turn 1"}]},
				{"role": "model", "parts": [
					{"text": "answer via extra_content", "extra_content": {"google": {"thought_signature": "` + foreignSig + `", "keep": "yes"}}},
					{"text": "answer via dup", "thoughtSignature": "` + sentinel + `", "thoughtSignature": "` + foreignSig + `"}
				]},
				{"role": "user", "parts": [{"text": "run tools"}]},
				{"role": "model", "parts": [
					{
						"functionCall": {"id": "call-1", "name": "read", "args": {"path": "/a"}, "thought_signature": "` + foreignSig + `"},
						"thoughtSignature": "` + sentinel + `",
						"thoughtSignature": "` + foreignSig + `",
						"extra_content": {"google": {"thought_signature": "` + foreignSig + `"}}
					},
					{
						"functionCall": {"id": "call-2", "name": "read", "args": {"path": "/b"}},
						"thought_signature": "` + foreignSig + `"
					}
				]},
				{"role": "user", "parts": [
					{"functionResponse": {"id": "call-1", "name": "read", "response": {"ok": true}, "thought_signature": "` + foreignSig + `"}},
					{"functionResponse": {"id": "call-2", "name": "read", "response": {"ok": true}}}
				]}
			]
		}
	}`)

	for _, stream := range []bool{false, true} {
		name := "non_stream"
		if stream {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			var capturedBody []byte
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, errRead := io.ReadAll(r.Body)
				if errRead != nil {
					t.Errorf("read request body: %v", errRead)
					return
				}
				capturedBody = body
				if stream {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = w.Write([]byte(`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}}` + "\n\n"))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}}`))
			}))
			defer server.Close()

			exec := NewAntigravityExecutor(&config.Config{})
			auth := testAntigravityAuth(server.URL)
			auth.ID = "auth-alias-dup-" + name
			auth.Metadata["project_id"] = "proj-alias-dup"
			opts := cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatAntigravity,
				ResponseFormat:  sdktranslator.FormatAntigravity,
				Stream:          stream,
				OriginalRequest: payload,
				Metadata: map[string]any{
					cliproxyexecutor.CrossAccountFailoverMetadataKey: true,
				},
			}
			req := cliproxyexecutor.Request{Model: "gemini-4-carbon-high", Payload: payload}
			if stream {
				res, errStream := exec.ExecuteStream(context.Background(), auth, req, opts)
				if errStream != nil {
					t.Fatalf("ExecuteStream() error = %v", errStream)
				}
				for chunk := range res.Chunks {
					if chunk.Err != nil {
						t.Fatalf("stream chunk error = %v", chunk.Err)
					}
				}
			} else {
				if _, errExec := exec.Execute(context.Background(), auth, req, opts); errExec != nil {
					t.Fatalf("Execute() error = %v", errExec)
				}
			}

			if strings.Contains(string(capturedBody), foreignSig) {
				t.Fatalf("final upstream request leaked foreign signature: %s", capturedBody)
			}
			if got := ojson.GetBytes(capturedBody, "request.contents.1.parts.0.extra_content.google.keep").String(); got != "yes" {
				t.Fatalf("non-signature extra_content.google sibling was lost: %s", capturedBody)
			}
			if ojson.GetBytes(capturedBody, "request.contents.1.parts.0.extra_content.google.thought_signature").Exists() {
				t.Fatalf("extra_content.google.thought_signature survived: %s", capturedBody)
			}
			if got := ojson.GetBytes(capturedBody, "request.contents.3.parts.0.thoughtSignature").String(); got != sentinel {
				t.Fatalf("first functionCall thoughtSignature = %q, want %q; body=%s", got, sentinel, capturedBody)
			}
			if ojson.GetBytes(capturedBody, "request.contents.3.parts.0.functionCall.thought_signature").Exists() {
				t.Fatalf("nested functionCall.thought_signature survived: %s", capturedBody)
			}
			if ojson.GetBytes(capturedBody, "request.contents.3.parts.1.thought_signature").Exists() ||
				ojson.GetBytes(capturedBody, "request.contents.3.parts.1.thoughtSignature").Exists() {
				t.Fatalf("second parallel functionCall retained signature: %s", capturedBody)
			}
			if ojson.GetBytes(capturedBody, "request.contents.4.parts.0.functionResponse.thought_signature").Exists() {
				t.Fatalf("functionResponse.thought_signature survived: %s", capturedBody)
			}
		})
	}
}

func TestAntigravityFailoverScrubsClaudeThinkingSignaturesStreamAndNonStream(t *testing.T) {
	sigA := signaturetest.AntigravityCAQSWithChannel(18)
	sigB := signaturetest.AntigravityCAQSWithChannel(19)
	sentinel := internalsignature.GeminiSkipThoughtSignatureValidator

	buildClaudeHistory := func() []byte {
		return []byte(`{
			"request": {
				"sessionId": "sess-claude-failover",
				"contents": [
					{"role": "user", "parts": [{"text": "turn 1"}]},
					{"role": "model", "parts": [
						{"text": "account A thinking", "thought": true, "thoughtSignature": "` + sigA + `"},
						{"text": "", "thoughtSignature": "` + sigA + `"},
						{"functionCall": {"id": "call-a", "name": "read", "args": {"path": "/a"}}, "thoughtSignature": "` + sigA + `"}
					]},
					{"role": "user", "parts": [{"functionResponse": {"id": "call-a", "name": "read", "response": {"ok": true}}}]},
					{"role": "model", "parts": [
						{"text": "account A thinking-only turn", "thought": true, "thoughtSignature": "` + sigA + `"}
					]},
					{"role": "user", "parts": [{"text": "turn 2"}]},
					{"role": "model", "parts": [
						{"text": "account B thinking", "thought": true, "thoughtSignature": "` + sigB + `"},
						{"text": "account B reply"}
					]},
					{"role": "user", "parts": [{"text": "turn 3"}]}
				]
			}
		}`)
	}

	for _, mode := range []string{"stream", "non_stream", "count_tokens"} {
		t.Run(mode, func(t *testing.T) {
			cache.ClearAntigravityCredentialSignatures()
			t.Cleanup(cache.ClearAntigravityCredentialSignatures)
			var capturedBody []byte
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, errRead := io.ReadAll(r.Body)
				if errRead != nil {
					t.Errorf("read request body: %v", errRead)
					return
				}
				capturedBody = body
				if mode == "count_tokens" {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"totalTokens": 123}`))
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte(`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}}` + "\n\n"))
			}))
			defer server.Close()

			exec := NewAntigravityExecutor(&config.Config{})
			authB := testAntigravityAuth(server.URL)
			authB.ID = "auth-claude-b-" + mode
			authB.Metadata["project_id"] = "proj-claude-b"
			// Pre-record sigB as owned by authB (as would happen after Turn 2 succeeded on authB).
			cache.RecordAntigravityCredentialSignature(antigravitySignatureOwnershipScope(authB), sigB)

			payload := buildClaudeHistory()
			opts := cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatAntigravity,
				ResponseFormat:  sdktranslator.FormatAntigravity,
				Stream:          mode == "stream",
				OriginalRequest: payload,
				Metadata: map[string]any{
					cliproxyexecutor.CrossAccountFailoverMetadataKey: true,
				},
			}
			req := cliproxyexecutor.Request{Model: "claude-sonnet-5-5-high", Payload: payload}
			switch mode {
			case "stream":
				res, errStream := exec.ExecuteStream(context.Background(), authB, req, opts)
				if errStream != nil {
					t.Fatalf("ExecuteStream() error = %v", errStream)
				}
				for chunk := range res.Chunks {
					if chunk.Err != nil {
						t.Fatalf("stream chunk error = %v", chunk.Err)
					}
				}
			case "non_stream":
				if _, errExec := exec.Execute(context.Background(), authB, req, opts); errExec != nil {
					t.Fatalf("Execute() error = %v", errExec)
				}
			case "count_tokens":
				if _, errCount := exec.CountTokens(context.Background(), authB, req, opts); errCount != nil {
					t.Fatalf("CountTokens() error = %v", errCount)
				}
			}

			bodyStr := string(capturedBody)
			if strings.Contains(bodyStr, sigA) {
				t.Fatalf("Claude failover (%s) leaked Account A CAQS signature upstream: %s", mode, bodyStr)
			}
			if strings.Contains(bodyStr, "account A thinking") {
				t.Fatalf("Claude failover (%s) retained foreign thinking block text: %s", mode, bodyStr)
			}
			if strings.Contains(bodyStr, sentinel) {
				t.Fatalf("Claude failover (%s) must never inject Gemini bypass sentinel %q: %s", mode, sentinel, bodyStr)
			}
			if !strings.Contains(bodyStr, sigB) || !strings.Contains(bodyStr, "account B thinking") {
				t.Fatalf("Claude failover (%s) unexpectedly dropped authB's own thinking block/signature: %s", mode, bodyStr)
			}
			// Verify Turn 1 model parts contain only functionCall (no empty text carrier, no thought).
			turn1Parts := ojson.GetBytes(capturedBody, "request.contents.1.parts").Array()
			if len(turn1Parts) != 1 || !turn1Parts[0].Get("functionCall").Exists() {
				t.Fatalf("Claude failover (%s) turn 1 parts = %v, want only functionCall", mode, turn1Parts)
			}
		})
	}
}

func TestAntigravityFailoverScrubsDuplicateParentKeysInSerializedUpstreamBytes(t *testing.T) {
	cache.ClearAntigravityCredentialSignatures()
	t.Cleanup(cache.ClearAntigravityCredentialSignatures)

	foreignGeminiSig1 := issue4959GeminiThoughtSignature()
	foreignGeminiSig2 := testValidGeminiTinkSignature(0x61)
	foreignClaudeSig1 := signaturetest.AntigravityCAQSWithChannel(25)
	foreignClaudeSig2 := signaturetest.AntigravityCAQSWithChannel(26)
	sentinel := internalsignature.GeminiSkipThoughtSignatureValidator

	t.Run("gemini duplicate parts and functionCall keys emit zero foreign signatures upstream", func(t *testing.T) {
		var capturedBody []byte
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var errRead error
			capturedBody, errRead = io.ReadAll(r.Body)
			if errRead != nil {
				t.Errorf("read body: %v", errRead)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}}` + "\n\n"))
		}))
		defer server.Close()

		exec := NewAntigravityExecutor(&config.Config{})
		auth := testAntigravityAuth(server.URL)
		auth.ID = "auth-dup-parent-gemini"
		auth.Metadata["project_id"] = "proj-dup-parent-gemini"

		payload := []byte(`{
			"request": {
				"contents": [
					{"role": "user", "parts": [{"text": "run"}]},
					{
						"role": "model",
						"parts": [{"text": "shadowed decoy", "thoughtSignature": "` + foreignGeminiSig1 + `"}],
						"parts": [
							{
								"functionCall": {"id": "call-1", "name": "read", "args": {}},
								"functionCall": {"id": "call-1", "name": "read", "args": {"path": "/tmp/a"}, "thoughtSignature": "` + foreignGeminiSig2 + `"}
							}
						]
					},
					{"role": "user", "parts": [{"functionResponse": {"id": "call-1", "name": "read", "response": {"ok": true}}}]}
				]
			}
		}`)

		stream, errStream := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: payload,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			ResponseFormat:  sdktranslator.FormatAntigravity,
			Stream:          true,
			OriginalRequest: payload,
			Metadata:        map[string]any{cliproxyexecutor.CrossAccountFailoverMetadataKey: true},
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		for chunk := range stream.Chunks {
			if chunk.Err != nil {
				t.Fatalf("stream chunk error = %v", chunk.Err)
			}
		}

		bodyStr := string(capturedBody)
		if strings.Contains(bodyStr, foreignGeminiSig1) || strings.Contains(bodyStr, foreignGeminiSig2) {
			t.Fatalf("final serialized Gemini upstream bytes leaked foreign signature: %s", bodyStr)
		}
		if got := ojson.GetBytes(capturedBody, "request.contents.1.parts.0.thoughtSignature").String(); got != sentinel {
			t.Fatalf("first functionCall thoughtSignature = %q, want %q; body=%s", got, sentinel, bodyStr)
		}
	})

	t.Run("claude duplicate parts and functionCall keys emit zero foreign signatures upstream", func(t *testing.T) {
		var capturedBody []byte
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var errRead error
			capturedBody, errRead = io.ReadAll(r.Body)
			if errRead != nil {
				t.Errorf("read body: %v", errRead)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}}` + "\n\n"))
		}))
		defer server.Close()

		exec := NewAntigravityExecutor(&config.Config{})
		auth := testAntigravityAuth(server.URL)
		auth.ID = "auth-dup-parent-claude"
		auth.Metadata["project_id"] = "proj-dup-parent-claude"

		payload := []byte(`{
			"request": {
				"contents": [
					{"role": "user", "parts": [{"text": "run"}]},
					{
						"role": "model",
						"parts": [{"text": "shadowed decoy", "thought": true, "thoughtSignature": "` + foreignClaudeSig1 + `"}],
						"parts": [
							{"text": "foreign claude thought", "thought": true, "thoughtSignature": "` + foreignClaudeSig2 + `"},
							{
								"functionCall": {"id": "call-1", "name": "read", "args": {}},
								"functionCall": {"id": "call-1", "name": "read", "args": {"path": "/tmp/b"}, "thoughtSignature": "` + foreignClaudeSig1 + `"}
							}
						]
					},
					{"role": "user", "parts": [{"functionResponse": {"id": "call-1", "name": "read", "response": {"ok": true}}}]}
				]
			}
		}`)

		stream, errStream := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "claude-sonnet-5-5-high",
			Payload: payload,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			ResponseFormat:  sdktranslator.FormatAntigravity,
			Stream:          true,
			OriginalRequest: payload,
			Metadata:        map[string]any{cliproxyexecutor.CrossAccountFailoverMetadataKey: true},
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		for chunk := range stream.Chunks {
			if chunk.Err != nil {
				t.Fatalf("stream chunk error = %v", chunk.Err)
			}
		}

		bodyStr := string(capturedBody)
		if strings.Contains(bodyStr, foreignClaudeSig1) || strings.Contains(bodyStr, foreignClaudeSig2) {
			t.Fatalf("final serialized Claude upstream bytes leaked foreign signature: %s", bodyStr)
		}
		if strings.Contains(bodyStr, sentinel) {
			t.Fatalf("Claude upstream bytes must never contain Gemini sentinel: %s", bodyStr)
		}
		if strings.Contains(bodyStr, "foreign claude thought") {
			t.Fatalf("Claude upstream bytes retained foreign thinking block: %s", bodyStr)
		}
	})

	t.Run("gemini mixed request object and top-level contents emits zero foreign signatures upstream", func(t *testing.T) {
		var capturedBody []byte
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var errRead error
			capturedBody, errRead = io.ReadAll(r.Body)
			if errRead != nil {
				t.Errorf("read body: %v", errRead)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}}` + "\n\n"))
		}))
		defer server.Close()

		exec := NewAntigravityExecutor(&config.Config{})
		auth := testAntigravityAuth(server.URL)
		auth.ID = "auth-mixed-payload-gemini"
		auth.Metadata["project_id"] = "proj-mixed-payload-gemini"

		payload := []byte(`{
			"request": {"labels": {}},
			"contents": [
				{"role": "user", "parts": [{"text": "run"}]},
				{"role": "model", "parts": [{"functionCall": {"id": "call-1", "name": "read", "args": {}}, "thoughtSignature": "` + foreignGeminiSig2 + `"}]},
				{"role": "user", "parts": [{"functionResponse": {"id": "call-1", "name": "read", "response": {"ok": true}}}]}
			]
		}`)

		stream, errStream := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: payload,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			ResponseFormat:  sdktranslator.FormatAntigravity,
			Stream:          true,
			OriginalRequest: payload,
			Metadata:        map[string]any{cliproxyexecutor.CrossAccountFailoverMetadataKey: true},
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		for chunk := range stream.Chunks {
			if chunk.Err != nil {
				t.Fatalf("stream chunk error = %v", chunk.Err)
			}
		}

		bodyStr := string(capturedBody)
		if strings.Contains(bodyStr, foreignGeminiSig2) {
			t.Fatalf("final serialized Gemini mixed upstream bytes leaked foreign signature: %s", bodyStr)
		}
	})

	t.Run("claude mixed request object and top-level contents emits zero foreign signatures upstream", func(t *testing.T) {
		var capturedBody []byte
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var errRead error
			capturedBody, errRead = io.ReadAll(r.Body)
			if errRead != nil {
				t.Errorf("read body: %v", errRead)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}}` + "\n\n"))
		}))
		defer server.Close()

		exec := NewAntigravityExecutor(&config.Config{})
		auth := testAntigravityAuth(server.URL)
		auth.ID = "auth-mixed-payload-claude"
		auth.Metadata["project_id"] = "proj-mixed-payload-claude"

		payload := []byte(`{
			"request": {"labels": {}},
			"contents": [
				{"role": "user", "parts": [{"text": "run"}]},
				{"role": "model", "parts": [
					{"text": "mixed foreign claude thought", "thought": true, "thoughtSignature": "` + foreignClaudeSig1 + `"},
					{"functionCall": {"id": "call-1", "name": "read", "args": {}}, "thoughtSignature": "` + foreignClaudeSig2 + `"}
				]},
				{"role": "user", "parts": [{"functionResponse": {"id": "call-1", "name": "read", "response": {"ok": true}}}]}
			]
		}`)

		stream, errStream := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "claude-sonnet-5-5-high",
			Payload: payload,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			ResponseFormat:  sdktranslator.FormatAntigravity,
			Stream:          true,
			OriginalRequest: payload,
			Metadata:        map[string]any{cliproxyexecutor.CrossAccountFailoverMetadataKey: true},
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		for chunk := range stream.Chunks {
			if chunk.Err != nil {
				t.Fatalf("stream chunk error = %v", chunk.Err)
			}
		}

		bodyStr := string(capturedBody)
		if strings.Contains(bodyStr, foreignClaudeSig1) || strings.Contains(bodyStr, foreignClaudeSig2) {
			t.Fatalf("final serialized Claude mixed upstream bytes leaked foreign signature: %s", bodyStr)
		}
		if strings.Contains(bodyStr, sentinel) {
			t.Fatalf("final serialized Claude mixed upstream bytes unexpectedly contained Gemini sentinel: %s", bodyStr)
		}
		if strings.Contains(bodyStr, "mixed foreign claude thought") {
			t.Fatalf("final serialized Claude mixed upstream bytes retained foreign thinking block: %s", bodyStr)
		}
	})
}
