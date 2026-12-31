package executor

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	internalcache "github.com/router-for-me/CLIProxyAPI/v8/internal/cache"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	internalsignature "github.com/router-for-me/CLIProxyAPI/v8/internal/signature"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func vertexMixedWrappedAndBareTinkHistory(bareSig, wrappedSig string) []byte {
	return []byte(`{"contents":[` +
		`{"role":"user","parts":[{"text":"step 1"}]},` +
		`{"role":"model","parts":[` +
		`{"functionCall":{"name":"list_dir","args":{"path":"."}},"thoughtSignature":"` + bareSig + `"},` +
		`{"text":"vertex note","thoughtSignature":"` + bareSig + `"}]},` +
		`{"role":"user","parts":[{"functionResponse":{"name":"list_dir","response":{"files":[]}}}]},` +
		`{"role":"model","parts":[` +
		`{"text":"wrapped thought","thought":true,"thoughtSignature":"` + wrappedSig + `"},` +
		`{"functionCall":{"name":"list_dir","args":{"path":"src"}},"thoughtSignature":"` + wrappedSig + `"},` +
		`{"functionCall":{"name":"list_dir","args":{"path":"pkg"}},"thoughtSignature":"` + wrappedSig + `"},` +
		`{"text":"wrapped note","thoughtSignature":"` + wrappedSig + `"}]},` +
		`{"role":"user","parts":[` +
		`{"functionResponse":{"name":"list_dir","response":{"files":["a.go"]}}},` +
		`{"functionResponse":{"name":"list_dir","response":{"files":["b.go"]}}}]}` +
		`],"tools":[{"functionDeclarations":[{"name":"list_dir","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}]}]}`)
}

func newVertexWrappedSignatureTestServer(t *testing.T, mu *sync.Mutex, captured *[]byte) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"mock-vertex-token","token_type":"Bearer","expires_in":3600}`))
			return
		}
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Errorf("read request body: %v", errRead)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		*captured = append([]byte(nil), body...)
		mu.Unlock()

		switch {
		case bytes.Contains([]byte(r.URL.Path), []byte("streamGenerateContent")):
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: " + vertexBareTinkTestOKResponse + "\n\n"))
		case bytes.Contains([]byte(r.URL.Path), []byte("countTokens")):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"totalTokens":42}`))
		case bytes.Contains([]byte(r.URL.Path), []byte("/interactions")):
			if ojson.GetBytes(body, "stream").Bool() {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte(`data: {"event_type":"interaction.complete","interaction":{"id":"inter_1","status":"completed","outputs":[{"type":"text","text":"ok"}]}}` + "\n\n"))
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

func newVertexRedirectContext(t *testing.T, serverURL string) context.Context {
	t.Helper()
	targetURL, errParse := url.Parse(serverURL)
	if errParse != nil {
		t.Fatal(errParse)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	t.Cleanup(transport.CloseIdleConnections)
	return context.WithValue(context.Background(), "cliproxy.roundtripper", issue6258RedirectTransport{
		target: targetURL,
		base:   transport,
	})
}

func newVertexServiceAccountAuth(t *testing.T, serverURL string, interactions bool, customBaseURL string) *cliproxyauth.Auth {
	t.Helper()
	var sa map[string]any
	if errUnmarshal := json.Unmarshal(testVertexServiceAccountJSON(t, serverURL+"/token"), &sa); errUnmarshal != nil {
		t.Fatal(errUnmarshal)
	}
	meta := map[string]any{
		"project_id":      "proxy-test",
		"location":        "global",
		"service_account": sa,
	}
	if interactions {
		meta["interactions"] = true
	}
	var attrs map[string]string
	if customBaseURL != "" {
		attrs = map[string]string{"base_url": customBaseURL}
	}
	return &cliproxyauth.Auth{
		ID:         "vertex-sa-test",
		Provider:   "vertex",
		Attributes: attrs,
		Metadata:   meta,
	}
}

func assertGoogleVertexMixedHistorySanitized(t *testing.T, body []byte, bareSig, wrappedSig string) {
	t.Helper()
	if bytes.Contains(body, []byte(wrappedSig)) {
		t.Fatalf("Google Vertex request leaked wrapped AI Studio signature: %s", body)
	}
	if got := ojson.GetBytes(body, "contents.1.parts.0.thoughtSignature").String(); got != bareSig {
		t.Fatalf("Vertex bare-Tink functionCall signature = %q, want preserved %q; body=%s", got, bareSig, body)
	}
	if got := ojson.GetBytes(body, "contents.1.parts.1.thoughtSignature").String(); got != bareSig {
		t.Fatalf("Vertex bare-Tink text signature = %q, want preserved %q; body=%s", got, bareSig, body)
	}
	if ojson.GetBytes(body, "contents.3.parts.0.thoughtSignature").Exists() {
		t.Fatalf("wrapped thought part signature must be dropped; body=%s", body)
	}
	if !ojson.GetBytes(body, "contents.3.parts.0.thought").Bool() {
		t.Fatalf("wrapped thought part itself must stay intact; body=%s", body)
	}
	if got := ojson.GetBytes(body, "contents.3.parts.1.thoughtSignature").String(); got != internalsignature.GeminiSkipThoughtSignatureValidator {
		t.Fatalf("wrapped first functionCall signature = %q, want bypass sentinel; body=%s", got, body)
	}
	if ojson.GetBytes(body, "contents.3.parts.2.thoughtSignature").Exists() {
		t.Fatalf("wrapped sibling functionCall signature must be dropped; body=%s", body)
	}
	if ojson.GetBytes(body, "contents.3.parts.3.thoughtSignature").Exists() {
		t.Fatalf("wrapped text part signature must be dropped; body=%s", body)
	}
}

func TestGeminiVertexExecutorSanitizesWrappedSignaturesOnGoogleHosts(t *testing.T) {
	bareSig := testVertexBareTinkSignature()
	wrappedSig := testNativeGemini3ThoughtSignature()
	payload := vertexMixedWrappedAndBareTinkHistory(bareSig, wrappedSig)

	type authCase struct {
		name      string
		makeAuth  func(t *testing.T, serverURL string) *cliproxyauth.Auth
		runAllOps bool
	}
	authCases := []authCase{
		{
			name: "service_account",
			makeAuth: func(t *testing.T, serverURL string) *cliproxyauth.Auth {
				return newVertexServiceAccountAuth(t, serverURL, false, "")
			},
			runAllOps: true,
		},
		{
			name: "api_key_default_google_host",
			makeAuth: func(t *testing.T, _ string) *cliproxyauth.Auth {
				return &cliproxyauth.Auth{
					ID:         "vertex-key-default",
					Provider:   "vertex",
					Attributes: map[string]string{"api_key": "test-vertex-key"},
				}
			},
			runAllOps: true,
		},
		{
			name: "api_key_regional_google_host",
			makeAuth: func(t *testing.T, _ string) *cliproxyauth.Auth {
				return &cliproxyauth.Auth{
					ID:       "vertex-key-regional",
					Provider: "vertex",
					Attributes: map[string]string{
						"api_key":  "test-vertex-key",
						"base_url": "https://us-central1-aiplatform.googleapis.com",
					},
				}
			},
		},
		{
			name: "api_key_rep_google_host",
			makeAuth: func(t *testing.T, _ string) *cliproxyauth.Auth {
				return &cliproxyauth.Auth{
					ID:       "vertex-key-rep",
					Provider: "vertex",
					Attributes: map[string]string{
						"api_key":  "test-vertex-key",
						"base_url": "https://aiplatform.us.rep.googleapis.com",
					},
				}
			},
		},
	}

	for _, ac := range authCases {
		ops := []string{"execute"}
		if ac.runAllOps {
			ops = []string{"execute", "stream", "count_tokens"}
		}
		for _, op := range ops {
			t.Run(ac.name+"/"+op, func(t *testing.T) {
				var mu sync.Mutex
				var captured []byte
				server := newVertexWrappedSignatureTestServer(t, &mu, &captured)
				defer server.Close()

				ctx := newVertexRedirectContext(t, server.URL)
				auth := ac.makeAuth(t, server.URL)
				exec := NewGeminiVertexExecutor(&config.Config{})
				req := cliproxyexecutor.Request{Model: "gemini-4-neon", Payload: payload}
				opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini}

				switch op {
				case "execute":
					if _, errExec := exec.Execute(ctx, auth, req, opts); errExec != nil {
						t.Fatalf("Execute() error = %v", errExec)
					}
				case "stream":
					res, errStream := exec.ExecuteStream(ctx, auth, req, opts)
					if errStream != nil {
						t.Fatalf("ExecuteStream() error = %v", errStream)
					}
					for chunk := range res.Chunks {
						if chunk.Err != nil {
							t.Fatalf("stream chunk error = %v", chunk.Err)
						}
					}
				case "count_tokens":
					if _, errCount := exec.CountTokens(ctx, auth, req, opts); errCount != nil {
						t.Fatalf("CountTokens() error = %v", errCount)
					}
				}

				mu.Lock()
				body := append([]byte(nil), captured...)
				mu.Unlock()
				assertGoogleVertexMixedHistorySanitized(t, body, bareSig, wrappedSig)
			})
		}
	}
}

func TestGeminiVertexExecutorSanitizesReplayedWrappedSignatureFromSharedCache(t *testing.T) {
	wrappedSig := testNativeGemini3ThoughtSignature()
	const model = "gemini-4-neon"

	authKinds := []string{"service_account", "api_key_default_google_host"}
	ops := []string{"execute", "stream", "count_tokens"}

	for _, authKind := range authKinds {
		for _, op := range ops {
			t.Run(authKind+"/"+op, func(t *testing.T) {
				internalcache.ClearAntigravityReasoningReplayCache()
				t.Cleanup(internalcache.ClearAntigravityReasoningReplayCache)

				var mu sync.Mutex
				var captured []byte
				server := newVertexWrappedSignatureTestServer(t, &mu, &captured)
				defer server.Close()

				sessionID := "sess-gemini-to-vertex-" + authKind + "-" + op
				asymOpts := cliproxyexecutor.Options{
					SourceFormat:   sdktranslator.FormatOpenAIResponse,
					ResponseFormat: sdktranslator.FormatOpenAIResponse,
					Headers:        http.Header{"X-Session-Id": []string{sessionID}},
				}

				// Turn 1: simulate Gemini API turn storing a protobuf-wrapped signature in shared KV.
				turn1Gemini := []byte(`{"contents":[{"role":"user","parts":[{"text":"Call get_weather"}]}]}`)
				doc1 := ojson.NewDoc(turn1Gemini)
				scope1, replayReq1, _, errPrep1 := prepareGeminiTopLevelReasoningReplayPayloadDoc(
					context.Background(),
					model,
					cliproxyexecutor.Request{Model: model, Payload: turn1Gemini},
					asymOpts,
					doc1,
				)
				if errPrep1 != nil || !scope1.valid() {
					t.Fatalf("prepare turn 1: scope=%+v err=%v", scope1, errPrep1)
				}
				geminiAPIResp := []byte(`{"candidates":[{"content":{"role":"model","parts":[{"thoughtSignature":"` + wrappedSig + `","functionCall":{"name":"get_weather","args":{"city":"Tokyo"},"id":"call_wrapped"}}]},"finishReason":"STOP"}]}`)
				cacheAntigravityReasoningReplayFromResponse(context.Background(), scope1, replayReq1, geminiAPIResp)

				// Turn 2: fail back over to Vertex via asymmetric OpenAI Responses payload.
				turn2Responses := []byte(`{
					"model": "gemini-4-neon",
					"input": [
						{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "Call get_weather"}]},
						{"type": "function_call", "call_id": "call_wrapped", "name": "get_weather", "arguments": "{\"city\":\"Tokyo\"}"},
						{"type": "function_call_output", "call_id": "call_wrapped", "output": "{\"result\":\"clear\"}"}
					]
				}`)
				ctx := newVertexRedirectContext(t, server.URL)
				var auth *cliproxyauth.Auth
				if authKind == "service_account" {
					auth = newVertexServiceAccountAuth(t, server.URL, false, "")
				} else {
					auth = &cliproxyauth.Auth{
						ID:         "vertex-key-replay",
						Provider:   "vertex",
						Attributes: map[string]string{"api_key": "test-vertex-key"},
					}
				}
				exec := NewGeminiVertexExecutor(&config.Config{})
				req := cliproxyexecutor.Request{Model: model, Payload: turn2Responses}

				switch op {
				case "execute":
					if _, errExec := exec.Execute(ctx, auth, req, asymOpts); errExec != nil {
						t.Fatalf("Execute() error = %v", errExec)
					}
				case "stream":
					res, errStream := exec.ExecuteStream(ctx, auth, req, asymOpts)
					if errStream != nil {
						t.Fatalf("ExecuteStream() error = %v", errStream)
					}
					for chunk := range res.Chunks {
						if chunk.Err != nil {
							t.Fatalf("stream chunk error = %v", chunk.Err)
						}
					}
				case "count_tokens":
					if _, errCount := exec.CountTokens(ctx, auth, req, asymOpts); errCount != nil {
						t.Fatalf("CountTokens() error = %v", errCount)
					}
				}

				mu.Lock()
				body := append([]byte(nil), captured...)
				mu.Unlock()
				if bytes.Contains(body, []byte(wrappedSig)) {
					t.Fatalf("post-replay Vertex request leaked cached wrapped signature: %s", body)
				}
				if got := ojson.GetBytes(body, "contents.1.parts.0.thoughtSignature").String(); got != internalsignature.GeminiSkipThoughtSignatureValidator {
					t.Fatalf("post-replay functionCall thoughtSignature = %q, want bypass sentinel; body=%s", got, body)
				}
			})
		}
	}
}

func TestGeminiVertexExecutorInteractionsDropsWrappedThoughtsOnGoogleHosts(t *testing.T) {
	bareSig := testVertexBareTinkSignature()
	wrappedSig := testNativeGemini3ThoughtSignature()

	payload := []byte(`{"model":"gemini-4-neon","input":[` +
		`{"type":"thought","signature":"` + bareSig + `"},` +
		`{"type":"thought","signature":"` + wrappedSig + `"},` +
		`{"role":"model","content":[` +
		`{"type":"thought","thoughtSignature":"` + bareSig + `"},` +
		`{"type":"thought","thoughtSignature":"` + wrappedSig + `"},` +
		`{"type":"text","text":"answer"}` +
		`]}]}`)

	authCases := []struct {
		name     string
		makeAuth func(t *testing.T, serverURL string) *cliproxyauth.Auth
	}{
		{
			name: "service_account",
			makeAuth: func(t *testing.T, serverURL string) *cliproxyauth.Auth {
				return newVertexServiceAccountAuth(t, serverURL, true, "")
			},
		},
		{
			name: "api_key_default_google_host",
			makeAuth: func(t *testing.T, _ string) *cliproxyauth.Auth {
				return &cliproxyauth.Auth{
					ID:       "vertex-key-inter-default",
					Provider: "vertex",
					Attributes: map[string]string{
						"api_key":      "test-vertex-key",
						"interactions": "true",
					},
				}
			},
		},
	}

	for _, ac := range authCases {
		for _, stream := range []bool{false, true} {
			mode := "execute"
			if stream {
				mode = "stream"
			}
			t.Run(ac.name+"/"+mode, func(t *testing.T) {
				var mu sync.Mutex
				var captured []byte
				server := newVertexWrappedSignatureTestServer(t, &mu, &captured)
				defer server.Close()

				ctx := newVertexRedirectContext(t, server.URL)
				auth := ac.makeAuth(t, server.URL)
				exec := NewGeminiVertexExecutor(&config.Config{})
				req := cliproxyexecutor.Request{Model: "gemini-4-neon", Payload: payload}
				opts := cliproxyexecutor.Options{
					SourceFormat:   sdktranslator.FormatInteractions,
					ResponseFormat: sdktranslator.FormatInteractions,
				}
				if stream {
					res, errStream := exec.ExecuteStream(ctx, auth, req, opts)
					if errStream != nil {
						t.Fatalf("ExecuteStream() error = %v", errStream)
					}
					for chunk := range res.Chunks {
						if chunk.Err != nil {
							t.Fatalf("stream chunk error = %v", chunk.Err)
						}
					}
				} else {
					if _, errExec := exec.Execute(ctx, auth, req, opts); errExec != nil {
						t.Fatalf("Execute() error = %v", errExec)
					}
				}

				mu.Lock()
				body := append([]byte(nil), captured...)
				mu.Unlock()
				if bytes.Contains(body, []byte(wrappedSig)) {
					t.Fatalf("Google Vertex Interactions leaked wrapped thought signature: %s", body)
				}
				items := ojson.GetBytes(body, "input").Array()
				if len(items) != 2 {
					t.Fatalf("input len = %d, want 2 (bare-Tink thought + model turn); body=%s", len(items), body)
				}
				if got := items[0].Get("signature").String(); got != bareSig {
					t.Fatalf("top-level thought signature = %q, want bare-Tink %q; body=%s", got, bareSig, body)
				}
				nested := items[1].Get("content").Array()
				if len(nested) != 2 {
					t.Fatalf("nested content len = %d, want 2 (bare-Tink thought + text); body=%s", len(nested), body)
				}
				if got := nested[0].Get("signature").String(); got != bareSig {
					t.Fatalf("nested thought signature = %q, want bare-Tink %q; body=%s", got, bareSig, body)
				}
				if got := nested[1].Get("text").String(); got != "answer" {
					t.Fatalf("nested text = %q, want answer; body=%s", got, body)
				}
			})
		}
	}
}

func TestGeminiVertexExecutorThirdPartyRelayPreservesWrappedAndBareTinkSignatures(t *testing.T) {
	bareSig := testVertexBareTinkSignature()
	wrappedSig := testNativeGemini3ThoughtSignature()

	t.Run("contents_paths", func(t *testing.T) {
		payload := vertexMixedWrappedAndBareTinkHistory(bareSig, wrappedSig)
		for _, op := range []string{"execute", "stream", "count_tokens"} {
			t.Run(op, func(t *testing.T) {
				var mu sync.Mutex
				var captured []byte
				server := newVertexWrappedSignatureTestServer(t, &mu, &captured)
				defer server.Close()

				auth := &cliproxyauth.Auth{
					ID:       "vertex-third-party-relay",
					Provider: "vertex",
					Attributes: map[string]string{
						"api_key":  "test-relay-key",
						"base_url": server.URL,
					},
				}
				exec := NewGeminiVertexExecutor(&config.Config{})
				req := cliproxyexecutor.Request{Model: "gemini-4-neon", Payload: payload}
				opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini}

				switch op {
				case "execute":
					if _, errExec := exec.Execute(context.Background(), auth, req, opts); errExec != nil {
						t.Fatalf("Execute() error = %v", errExec)
					}
				case "stream":
					res, errStream := exec.ExecuteStream(context.Background(), auth, req, opts)
					if errStream != nil {
						t.Fatalf("ExecuteStream() error = %v", errStream)
					}
					for chunk := range res.Chunks {
						if chunk.Err != nil {
							t.Fatalf("stream chunk error = %v", chunk.Err)
						}
					}
				case "count_tokens":
					if _, errCount := exec.CountTokens(context.Background(), auth, req, opts); errCount != nil {
						t.Fatalf("CountTokens() error = %v", errCount)
					}
				}

				mu.Lock()
				body := append([]byte(nil), captured...)
				mu.Unlock()
				if got := ojson.GetBytes(body, "contents.1.parts.0.thoughtSignature").String(); got != bareSig {
					t.Fatalf("relay bare-Tink functionCall signature = %q, want %q", got, bareSig)
				}
				if got := ojson.GetBytes(body, "contents.3.parts.1.thoughtSignature").String(); got != wrappedSig {
					t.Fatalf("relay wrapped functionCall signature = %q, want %q; body=%s", got, wrappedSig, body)
				}
				if got := ojson.GetBytes(body, "contents.3.parts.3.thoughtSignature").String(); got != wrappedSig {
					t.Fatalf("relay wrapped text signature = %q, want %q; body=%s", got, wrappedSig, body)
				}
			})
		}
	})

	t.Run("interactions_paths", func(t *testing.T) {
		payload := []byte(`{"model":"gemini-4-neon","input":[` +
			`{"type":"thought","signature":"` + bareSig + `"},` +
			`{"type":"thought","signature":"` + wrappedSig + `"},` +
			`{"type":"text","text":"next"}` +
			`]}`)
		for _, stream := range []bool{false, true} {
			mode := "execute"
			if stream {
				mode = "stream"
			}
			t.Run(mode, func(t *testing.T) {
				var mu sync.Mutex
				var captured []byte
				server := newVertexWrappedSignatureTestServer(t, &mu, &captured)
				defer server.Close()

				auth := &cliproxyauth.Auth{
					ID:       "vertex-relay-inter",
					Provider: "vertex",
					Attributes: map[string]string{
						"api_key":      "test-relay-key",
						"base_url":     server.URL,
						"interactions": "true",
					},
				}
				exec := NewGeminiVertexExecutor(&config.Config{})
				req := cliproxyexecutor.Request{Model: "gemini-4-neon", Payload: payload}
				opts := cliproxyexecutor.Options{
					SourceFormat:   sdktranslator.FormatInteractions,
					ResponseFormat: sdktranslator.FormatInteractions,
				}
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

				mu.Lock()
				body := append([]byte(nil), captured...)
				mu.Unlock()
				if got := ojson.GetBytes(body, "input.0.signature").String(); got != bareSig {
					t.Fatalf("relay input.0.signature = %q, want %q; body=%s", got, bareSig, body)
				}
				if got := ojson.GetBytes(body, "input.1.signature").String(); got != wrappedSig {
					t.Fatalf("relay input.1.signature = %q, want %q; body=%s", got, wrappedSig, body)
				}
			})
		}
	})

	t.Run("replay_cache_preserves_opaque_relay_signature", func(t *testing.T) {
		const opaqueRelaySig = "opaque-third-party-relay-signature-token"
		const model = "gemini-4-neon"

		for _, op := range []string{"execute", "stream", "count_tokens"} {
			t.Run(op, func(t *testing.T) {
				internalcache.ClearAntigravityReasoningReplayCache()
				t.Cleanup(internalcache.ClearAntigravityReasoningReplayCache)

				var mu sync.Mutex
				var captured []byte
				server := newVertexWrappedSignatureTestServer(t, &mu, &captured)
				defer server.Close()

				asymOpts := cliproxyexecutor.Options{
					SourceFormat:   sdktranslator.FormatOpenAIResponse,
					ResponseFormat: sdktranslator.FormatOpenAIResponse,
					Headers:        http.Header{"X-Session-Id": []string{"sess-relay-opaque-" + op}},
				}

				turn1Gemini := []byte(`{"contents":[{"role":"user","parts":[{"text":"Call get_weather"}]}]}`)
				doc1 := ojson.NewDoc(turn1Gemini)
				scope1, replayReq1, _, errPrep1 := prepareGeminiTopLevelReasoningReplayPayloadDoc(
					context.Background(),
					model,
					cliproxyexecutor.Request{Model: model, Payload: turn1Gemini},
					asymOpts,
					doc1,
				)
				if errPrep1 != nil || !scope1.valid() {
					t.Fatalf("prepare turn 1: scope=%+v err=%v", scope1, errPrep1)
				}
				relayResp := []byte(`{"candidates":[{"content":{"role":"model","parts":[{"thoughtSignature":"` + opaqueRelaySig + `","functionCall":{"name":"get_weather","args":{"city":"Tokyo"},"id":"call_relay"}}]},"finishReason":"STOP"}]}`)
				cacheAntigravityReasoningReplayFromResponse(context.Background(), scope1, replayReq1, relayResp)

				turn2Responses := []byte(`{
					"model": "gemini-4-neon",
					"input": [
						{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "Call get_weather"}]},
						{"type": "function_call", "call_id": "call_relay", "name": "get_weather", "arguments": "{\"city\":\"Tokyo\"}"},
						{"type": "function_call_output", "call_id": "call_relay", "output": "{\"result\":\"clear\"}"}
					]
				}`)
				auth := &cliproxyauth.Auth{
					ID:       "vertex-relay-replay",
					Provider: "vertex",
					Attributes: map[string]string{
						"api_key":  "test-relay-key",
						"base_url": server.URL,
					},
				}
				exec := NewGeminiVertexExecutor(&config.Config{})
				req := cliproxyexecutor.Request{Model: model, Payload: turn2Responses}

				switch op {
				case "execute":
					if _, errExec := exec.Execute(context.Background(), auth, req, asymOpts); errExec != nil {
						t.Fatalf("Execute() error = %v", errExec)
					}
				case "stream":
					res, errStream := exec.ExecuteStream(context.Background(), auth, req, asymOpts)
					if errStream != nil {
						t.Fatalf("ExecuteStream() error = %v", errStream)
					}
					for chunk := range res.Chunks {
						if chunk.Err != nil {
							t.Fatalf("stream chunk error = %v", chunk.Err)
						}
					}
				case "count_tokens":
					if _, errCount := exec.CountTokens(context.Background(), auth, req, asymOpts); errCount != nil {
						t.Fatalf("CountTokens() error = %v", errCount)
					}
				}

				mu.Lock()
				body := append([]byte(nil), captured...)
				mu.Unlock()
				if got := ojson.GetBytes(body, "contents.1.parts.0.thoughtSignature").String(); got != opaqueRelaySig {
					t.Fatalf("relay post-replay functionCall thoughtSignature = %q, want preserved opaque %q; body=%s", got, opaqueRelaySig, body)
				}
			})
		}
	})

	t.Run("service_account_custom_relay_interactions", func(t *testing.T) {
		payload := []byte(`{"model":"gemini-4-neon","input":[` +
			`{"type":"thought","signature":"` + bareSig + `"},` +
			`{"type":"thought","signature":"` + wrappedSig + `"},` +
			`{"type":"text","text":"next"}` +
			`]}`)
		var mu sync.Mutex
		var captured []byte
		server := newVertexWrappedSignatureTestServer(t, &mu, &captured)
		defer server.Close()

		auth := newVertexServiceAccountAuth(t, server.URL, true, server.URL)
		exec := NewGeminiVertexExecutor(&config.Config{})
		req := cliproxyexecutor.Request{Model: "gemini-4-neon", Payload: payload}
		opts := cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatInteractions,
			ResponseFormat: sdktranslator.FormatInteractions,
		}
		if _, errExec := exec.Execute(context.Background(), auth, req, opts); errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}

		mu.Lock()
		body := append([]byte(nil), captured...)
		mu.Unlock()
		if got := ojson.GetBytes(body, "input.0.signature").String(); got != bareSig {
			t.Fatalf("relay SA input.0.signature = %q, want %q; body=%s", got, bareSig, body)
		}
		if got := ojson.GetBytes(body, "input.1.signature").String(); got != wrappedSig {
			t.Fatalf("relay SA input.1.signature = %q, want %q; body=%s", got, wrappedSig, body)
		}
	})

	t.Run("payload_config_remains_final_semantic_barrier_on_google_vertex", func(t *testing.T) {
		const overrideSig = "override-signature-from-payload-config"
		cfg := &config.Config{
			Payload: config.PayloadConfig{
				Override: []config.PayloadRule{
					{
						Models: []config.PayloadModelRule{{Name: "gemini-4-neon", Protocol: "gemini"}},
						Params: map[string]any{"contents.3.parts.1.thoughtSignature": overrideSig},
					},
					{
						Models: []config.PayloadModelRule{{Name: "gemini-4-neon", Protocol: "interactions"}},
						Params: map[string]any{"input.0.signature": overrideSig},
					},
				},
			},
		}

		var mu sync.Mutex
		var captured []byte
		server := newVertexWrappedSignatureTestServer(t, &mu, &captured)
		defer server.Close()

		ctx := newVertexRedirectContext(t, server.URL)
		exec := NewGeminiVertexExecutor(cfg)

		auth := &cliproxyauth.Auth{
			ID:         "vertex-key-payload-barrier",
			Provider:   "vertex",
			Attributes: map[string]string{"api_key": "test-vertex-key"},
		}
		req := cliproxyexecutor.Request{Model: "gemini-4-neon", Payload: vertexMixedWrappedAndBareTinkHistory(bareSig, wrappedSig)}
		opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini}
		if _, errExec := exec.Execute(ctx, auth, req, opts); errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}
		mu.Lock()
		gotContentsBody := append([]byte(nil), captured...)
		mu.Unlock()
		if got := ojson.GetBytes(gotContentsBody, "contents.3.parts.1.thoughtSignature").String(); got != overrideSig {
			t.Fatalf("contents payload override signature = %q, want %q; body=%s", got, overrideSig, gotContentsBody)
		}

		interAuth := &cliproxyauth.Auth{
			ID:       "vertex-key-inter-barrier",
			Provider: "vertex",
			Attributes: map[string]string{
				"api_key":      "test-vertex-key",
				"interactions": "true",
			},
		}
		interReq := cliproxyexecutor.Request{
			Model:   "gemini-4-neon",
			Payload: []byte(`{"model":"gemini-4-neon","input":[{"type":"thought","signature":"` + bareSig + `"},{"type":"thought","signature":"` + wrappedSig + `"},{"type":"text","text":"next"}]}`),
		}
		interOpts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatInteractions, ResponseFormat: sdktranslator.FormatInteractions}
		if _, errInter := exec.Execute(ctx, interAuth, interReq, interOpts); errInter != nil {
			t.Fatalf("Interactions Execute() error = %v", errInter)
		}
		mu.Lock()
		gotInterBody := append([]byte(nil), captured...)
		mu.Unlock()
		if got := ojson.GetBytes(gotInterBody, "input.0.signature").String(); got != overrideSig {
			t.Fatalf("interactions payload override signature = %q, want %q; body=%s", got, overrideSig, gotInterBody)
		}
	})
}
