package executor

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/cache"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	internalsignature "github.com/router-for-me/CLIProxyAPI/v8/internal/signature"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/signature/signaturetest"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestAntigravityFinalPayloadRejectsUnverifiedSignatureBeforeTransport(t *testing.T) {
	cache.ClearAntigravityCredentialSignatures()
	t.Cleanup(cache.ClearAntigravityCredentialSignatures)
	var upstreamCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"totalTokens":1}`))
	}))
	defer server.Close()
	const model = "gemini-3-flash"
	sig := signaturetest.AntigravityCAQSWithChannel(29)
	payload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}}`)
	opts := cliproxyexecutor.Options{OriginalRequest: payload, SourceFormat: sdktranslator.FormatAntigravity}
	credential := testAntigravityAuth(server.URL)
	credential.ID = "account-a"
	credential.Metadata["project_id"] = "project-a"
	other := testAntigravityAuth(server.URL)
	other.ID = "account-b"
	other.Metadata["access_token"] = "different-token"
	cache.RecordAntigravityCredentialSignatureContext(t.Context(), antigravitySignatureOwnershipScope(other), sig)
	cfg := &config.Config{Payload: config.PayloadConfig{Override: []config.PayloadRule{{
		Models: []config.PayloadModelRule{{Name: "gemini-*"}},
		Params: map[string]any{"contents.0.parts.0.thoughtSignature": sig},
	}}}}
	exec := NewAntigravityExecutor(cfg)
	req := cliproxyexecutor.Request{Model: model, Payload: payload}
	if _, err := exec.CountTokens(t.Context(), credential, req, opts); err == nil {
		t.Fatal("configured payload reintroduced another account's signature")
	}
	if got := upstreamCalls.Load(); got != 0 {
		t.Fatalf("final ownership check was bypassed: %d upstream calls", got)
	}

	cache.ClearAntigravityCredentialSignatures()
	cache.RecordAntigravityCredentialSignatureContext(t.Context(), antigravitySignatureOwnershipScope(credential), sig)
	if _, err := exec.CountTokens(t.Context(), credential, req, opts); err != nil {
		t.Fatalf("the verified owner could not use its signature: %v", err)
	}
	if got := upstreamCalls.Load(); got != 1 {
		t.Fatalf("expected one verified upstream call, got %d", got)
	}
}

func TestAntigravityFinalOwnershipChecksSystemInstructionsWithoutScanningApplicationData(t *testing.T) {
	cache.ClearAntigravityCredentialSignatures()
	t.Cleanup(cache.ClearAntigravityCredentialSignatures)
	sig := signaturetest.AntigravityCAQSWithChannel(32)
	cache.RecordAntigravityCredentialSignatureContext(t.Context(), "issuing-account", sig)
	other := cache.WithSignatureCacheScope(t.Context(), "other-account")
	owner := cache.WithSignatureCacheScope(t.Context(), "issuing-account")
	for _, payload := range []string{
		`{"systemInstruction":{"parts":[{"text":"instruction","thoughtSignature":"` + sig + `"}]}}`,
		`{"request":{"system_instruction":{"parts":[{"function_call":{"name":"f","thought_signature":"` + sig + `"}}]}}}`,
		`{"request":{"systemInstruction":{"parts":[{"extraContent":{"google":{"thought_signature":"` + sig + `"}}}]},"systemInstruction":{"parts":[{"text":"duplicate key"}]}}}`,
	} {
		if err := validateAntigravityPostFinalizeRequest(other, nil, ojson.NewDocString(payload)); err == nil {
			t.Fatalf("current account did not own finalized instruction signature: %s", payload)
		}
		if err := validateAntigravityPostFinalizeRequest(owner, nil, ojson.NewDocString(payload)); err != nil {
			t.Fatalf("verified instruction signature was rejected: %v", err)
		}
	}
	data := `{"request":{"system_instruction":{"parts":[{"function_call":{"name":"f","args":{"thought_signature":"application data"}}},{"functionResponse":{"response":{"thoughtSignature":"application data"}}}]},"tools":[{"functionDeclarations":[{"parameters":{"properties":{"thoughtSignature":{"type":"string"}}}}]}]}}`
	if err := validateAntigravityPostFinalizeRequest(other, nil, ojson.NewDocString(data)); err != nil {
		t.Fatalf("tool data or schema was misclassified as signature metadata: %v", err)
	}
}

func TestAntigravityCountTokensRequiresIssuingAccountForUpstreamSignature(t *testing.T) {
	cache.ClearAntigravityCredentialSignatures()
	t.Cleanup(cache.ClearAntigravityCredentialSignatures)
	const model = "gemini-3-flash"
	sig := issue4959GeminiThoughtSignature()
	countRequests := make(chan []byte, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == antigravityCountTokensPath {
			body, errRead := io.ReadAll(r.Body)
			if errRead != nil {
				t.Error(errRead)
				return
			}
			countRequests <- body
			_, _ = w.Write([]byte(`{"totalTokens":1}`))
			return
		}
		_, _ = w.Write([]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"call","name":"tool","args":{}},"thoughtSignature":"` + sig + `"}]},"finishReason":"STOP"}]}}`))
	}))
	defer server.Close()
	a := testAntigravityAuth(server.URL)
	a.ID = "count-owner"
	a.Metadata["project_id"] = "project"
	exec := NewAntigravityExecutor(&config.Config{})
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity}
	first := cliproxyexecutor.Request{Model: model, Payload: []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"first"}]}]}}`)}
	if _, err := exec.Execute(t.Context(), a, first, opts); err != nil {
		t.Fatal(err)
	}
	count := func(auth *cliproxyauth.Auth, signature string) error {
		req := cliproxyexecutor.Request{Model: model, Payload: []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"first"}]},{"role":"model","parts":[{"functionCall":{"id":"call","name":"tool","args":{}},"thoughtSignature":"` + signature + `"}]},{"role":"user","parts":[{"functionResponse":{"id":"call","name":"tool","response":{"ok":true}}}]}]}}`)}
		_, err := exec.CountTokens(t.Context(), auth, req, opts)
		return err
	}
	check := func(auth *cliproxyauth.Auth, given, want string, mayReject bool) {
		t.Helper()
		err := count(auth, given)
		select {
		case body := <-countRequests:
			got := ojson.GetBytes(body, "request.contents.1.parts.0.thoughtSignature").String()
			if err != nil || (want != "" && got != want) || (want == "" && got == given) {
				t.Fatalf("unexpected signature on CountTokens wire: %q (err=%v)", got, err)
			}
		default:
			if err == nil || !mayReject {
				t.Fatalf("no CountTokens request reached upstream: %v", err)
			}
		}
	}
	check(a, sig, sig, false)
	check(a, "signature", "", true)
	other := a.Clone()
	other.ID = "count-foreign"
	other.Metadata["access_token"] = "other-token"
	check(other, "skip_thought_signature_validator", "skip_thought_signature_validator", false)
	check(other, sig, "", true)
}

func TestAntigravityExecutor401RefreshReturnsRequestStop(t *testing.T) {
	original := statusErr{code: http.StatusForbidden, msg: "stop while refreshing", requestStop: true}
	got, ok := antigravity401RefreshErrorToReturn(original)
	if !ok || got == nil || got.Error() != original.Error() {
		t.Fatalf("refresh policy stop became the previous unauthorized response: (%v, %t)", got, ok)
	}
}

func TestAntigravityResponsesResumeScrubsUnverifiedThoughtSignatures(t *testing.T) {
	cache.ClearAntigravityCredentialSignatures()
	t.Cleanup(cache.ClearAntigravityCredentialSignatures)

	unverifiedGeminiSig := issue4959GeminiThoughtSignature()
	unverifiedClaudeSig := signaturetest.AntigravityCAQSWithChannel(33)
	sentinel := internalsignature.GeminiSkipThoughtSignatureValidator
	fnCarrier := "cpa-gemini-responses-carrier-v1:next:function:" + base64.RawStdEncoding.EncodeToString([]byte(unverifiedGeminiSig))
	textCarrier := "cpa-gemini-responses-carrier-v1:previous:text:" + base64.RawStdEncoding.EncodeToString([]byte(unverifiedGeminiSig))

	responsesPayload := []byte(`{
		"model": "gemini-4-carbon-high",
		"input": [
			{"role": "user", "content": [{"type": "input_text", "text": "check file"}]},
			{"type": "reasoning", "id": "rs_fn_1", "summary": [], "encrypted_content": "` + fnCarrier + `"},
			{"type": "function_call", "call_id": "call_1", "name": "read_file", "arguments": "{\"path\":\"a.txt\"}"},
			{"type": "function_call_output", "call_id": "call_1", "output": "ok"},
			{"role": "assistant", "content": [{"type": "output_text", "text": "done"}]},
			{"type": "reasoning", "id": "rs_txt_1", "summary": [], "encrypted_content": "` + textCarrier + `"},
			{"role": "user", "content": [{"type": "input_text", "text": "continue after upgrade"}]}
		]
	}`)

	for _, streaming := range []bool{false, true} {
		name := "gemini_responses_execute"
		if streaming {
			name = "gemini_responses_stream"
		}
		t.Run(name, func(t *testing.T) {
			cache.ClearAntigravityCredentialSignatures()
			var captured []byte
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, errRead := io.ReadAll(r.Body)
				if errRead != nil {
					t.Errorf("read request body: %v", errRead)
					return
				}
				captured = body
				if streaming {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = w.Write([]byte("data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"resumed\"}]},\"finishReason\":\"STOP\"}]}}\n\n"))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"resumed"}]},"finishReason":"STOP"}]}}`))
			}))
			defer server.Close()

			auth := testAntigravityAuth(server.URL)
			auth.ID = "resume-gemini-" + name
			auth.Metadata["project_id"] = "project-resume"
			exec := NewAntigravityExecutor(&config.Config{})
			req := cliproxyexecutor.Request{Model: "gemini-4-carbon-high", Payload: responsesPayload}
			opts := cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatOpenAIResponse,
				ResponseFormat:  sdktranslator.FormatOpenAIResponse,
				Stream:          streaming,
				OriginalRequest: responsesPayload,
			}

			if streaming {
				stream, errStream := exec.ExecuteStream(t.Context(), auth, req, opts)
				if errStream != nil {
					t.Fatalf("ExecuteStream() failed on unverified historical signature: %v", errStream)
				}
				for chunk := range stream.Chunks {
					if chunk.Err != nil {
						t.Fatalf("stream chunk error: %v", chunk.Err)
					}
				}
			} else {
				if _, errExec := exec.Execute(t.Context(), auth, req, opts); errExec != nil {
					t.Fatalf("Execute() failed on unverified historical signature: %v", errExec)
				}
			}

			if len(captured) == 0 {
				t.Fatal("upstream did not receive resumed request")
			}
			if strings.Contains(string(captured), unverifiedGeminiSig) {
				t.Fatalf("resumed request leaked unverified thoughtSignature upstream: %s", captured)
			}
			foundFunctionCallSentinel := false
			for _, content := range ojson.GetBytes(captured, "request.contents").Array() {
				for _, part := range content.Get("parts").Array() {
					if part.Get("functionCall").Exists() && part.Get("thoughtSignature").String() == sentinel {
						foundFunctionCallSentinel = true
					}
				}
			}
			if !foundFunctionCallSentinel {
				t.Fatalf("expected scrubbed functionCall part to carry %q; body=%s", sentinel, captured)
			}
		})
	}

	t.Run("gemini_extraContent_camelCase_unverified_signature_scrubbed", func(t *testing.T) {
		cache.ClearAntigravityCredentialSignatures()
		var captured []byte
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, errRead := io.ReadAll(r.Body)
			if errRead != nil {
				t.Errorf("read request body: %v", errRead)
				return
			}
			captured = body
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}}`))
		}))
		defer server.Close()

		auth := testAntigravityAuth(server.URL)
		auth.ID = "resume-camel-extracontent"
		auth.Metadata["project_id"] = "project-resume"
		exec := NewAntigravityExecutor(&config.Config{})
		payload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]},{"role":"model","parts":[{"functionCall":{"id":"call_1","name":"read","args":{}},"extraContent":{"google":{"thoughtSignature":"` + unverifiedGeminiSig + `"}}}]},{"role":"user","parts":[{"functionResponse":{"id":"call_1","name":"read","response":{"ok":true}}}]}]}}`)
		req := cliproxyexecutor.Request{Model: "gemini-4-carbon-high", Payload: payload}
		opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, ResponseFormat: sdktranslator.FormatAntigravity, OriginalRequest: payload}
		if _, errExec := exec.Execute(t.Context(), auth, req, opts); errExec != nil {
			t.Fatalf("Execute() failed on unverified extraContent.google.thoughtSignature: %v", errExec)
		}
		if strings.Contains(string(captured), unverifiedGeminiSig) {
			t.Fatalf("upstream payload leaked unverified extraContent signature: %s", captured)
		}
		if got := ojson.GetBytes(captured, "request.contents.1.parts.0.thoughtSignature").String(); got != sentinel {
			t.Fatalf("scrubbed functionCall thoughtSignature = %q, want %q; body=%s", got, sentinel, captured)
		}
	})

	t.Run("claude_unverified_thought_signature_scrubbed_without_gemini_sentinel", func(t *testing.T) {
		cache.ClearAntigravityCredentialSignatures()
		var captured []byte
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, errRead := io.ReadAll(r.Body)
			if errRead != nil {
				t.Errorf("read request body: %v", errRead)
				return
			}
			captured = body
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}}`))
		}))
		defer server.Close()

		auth := testAntigravityAuth(server.URL)
		auth.ID = "resume-claude"
		auth.Metadata["project_id"] = "project-resume"
		exec := NewAntigravityExecutor(&config.Config{})
		payload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]},{"role":"model","parts":[{"thought":true,"text":"stale reasoning","thoughtSignature":"` + unverifiedClaudeSig + `"},{"text":"previous answer"}]},{"role":"user","parts":[{"text":"follow up"}]}]}}`)
		req := cliproxyexecutor.Request{Model: "claude-opus-5-5-high", Payload: payload}
		opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, ResponseFormat: sdktranslator.FormatAntigravity, OriginalRequest: payload}
		if _, errExec := exec.Execute(t.Context(), auth, req, opts); errExec != nil {
			t.Fatalf("Execute() failed on unverified Claude thoughtSignature: %v", errExec)
		}
		if strings.Contains(string(captured), unverifiedClaudeSig) || strings.Contains(string(captured), sentinel) {
			t.Fatalf("scrubbed Claude payload leaked signature or Gemini sentinel: %s", captured)
		}
		if got := ojson.GetBytes(captured, "request.contents.1.parts.0.text").String(); got != "previous answer" {
			t.Fatalf("expected surviving Claude answer part, got %q; body=%s", got, captured)
		}
	})

	t.Run("systemInstruction_incoming_unverified_scrubbed_but_post_finalize_override_rejected", func(t *testing.T) {
		cache.ClearAntigravityCredentialSignatures()
		var captured []byte
		var upstreamCalls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			upstreamCalls.Add(1)
			body, errRead := io.ReadAll(r.Body)
			if errRead != nil {
				t.Errorf("read request body: %v", errRead)
				return
			}
			captured = body
			w.Header().Set("Content-Type", "application/json")
			if strings.Contains(r.URL.Path, "countTokens") {
				_, _ = w.Write([]byte(`{"totalTokens":42}`))
				return
			}
			_, _ = w.Write([]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}}`))
		}))
		defer server.Close()

		auth := testAntigravityAuth(server.URL)
		auth.ID = "resume-sysinst"
		auth.Metadata["project_id"] = "project-resume"
		exec := NewAntigravityExecutor(&config.Config{})
		payload := []byte(`{"request":{"systemInstruction":{"parts":[{"text":"be helpful","thoughtSignature":"` + unverifiedGeminiSig + `"}]},"contents":[{"role":"user","parts":[{"text":"hello"}]}]}}`)
		req := cliproxyexecutor.Request{Model: "gemini-4-carbon-high", Payload: payload}
		opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, ResponseFormat: sdktranslator.FormatAntigravity, OriginalRequest: payload}
		if _, errExec := exec.Execute(t.Context(), auth, req, opts); errExec != nil {
			t.Fatalf("Execute() failed on incoming unverified systemInstruction signature: %v", errExec)
		}
		if strings.Contains(string(captured), unverifiedGeminiSig) {
			t.Fatalf("upstream payload leaked unverified systemInstruction signature: %s", captured)
		}
		if !strings.Contains(string(captured), "be helpful") {
			t.Fatalf("systemInstruction text was unexpectedly lost: %s", captured)
		}

		// Payload override injecting an unverified signature into systemInstruction
		// after scrubbing must still be rejected by post-finalize ownership validation.
		overrideExec := NewAntigravityExecutor(&config.Config{Payload: config.PayloadConfig{Override: []config.PayloadRule{{
			Models: []config.PayloadModelRule{{Name: "gemini-*"}},
			Params: map[string]any{"systemInstruction.parts.0.thoughtSignature": unverifiedGeminiSig},
		}}}})
		cleanPayload := []byte(`{"request":{"systemInstruction":{"parts":[{"text":"be helpful"}]},"contents":[{"role":"user","parts":[{"text":"hello"}]}]}}`)
		if _, errOverride := overrideExec.Execute(t.Context(), auth, cliproxyexecutor.Request{Model: "gemini-4-carbon-high", Payload: cleanPayload}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, ResponseFormat: sdktranslator.FormatAntigravity, OriginalRequest: cleanPayload}); errOverride == nil {
			t.Fatal("payload override injecting unverified systemInstruction signature was not rejected")
		}
		callsBeforeCT := upstreamCalls.Load()
		if _, errOverrideCT := overrideExec.CountTokens(t.Context(), auth, cliproxyexecutor.Request{Model: "gemini-4-carbon-high", Payload: cleanPayload}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, ResponseFormat: sdktranslator.FormatAntigravity, OriginalRequest: cleanPayload}); errOverrideCT == nil {
			t.Fatal("CountTokens payload override injecting unverified systemInstruction signature was not rejected")
		} else if !strings.Contains(errOverrideCT.Error(), "Antigravity thought signature ownership could not be verified") {
			t.Fatalf("CountTokens payload override returned unexpected error: %v", errOverrideCT)
		}
		if gotCalls := upstreamCalls.Load(); gotCalls != callsBeforeCT {
			t.Fatalf("CountTokens payload override unexpectedly reached upstream (%d -> %d calls)", callsBeforeCT, gotCalls)
		}
	})
}

func TestAntigravityReplayHitWithExpiredOwnershipScrubsReplayedSignature(t *testing.T) {
	cache.ClearAntigravityCredentialSignatures()
	cache.ClearAntigravityReasoningReplayCache()
	t.Cleanup(func() {
		cache.ClearAntigravityCredentialSignatures()
		cache.ClearAntigravityReasoningReplayCache()
	})

	replayedSig := issue4959GeminiThoughtSignature()
	sentinel := internalsignature.GeminiSkipThoughtSignatureValidator

	for _, mode := range []string{"execute", "stream", "count_tokens"} {
		streaming := mode == "stream"
		t.Run(mode, func(t *testing.T) {
			cache.ClearAntigravityCredentialSignatures()
			cache.ClearAntigravityReasoningReplayCache()

			var callCount atomic.Int32
			var turn2Body []byte
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, errRead := io.ReadAll(r.Body)
				if errRead != nil {
					t.Errorf("read request body: %v", errRead)
					return
				}
				n := callCount.Add(1)
				if n == 1 {
					resp := `{"response":{"candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"plan","thoughtSignature":"` + replayedSig + `"},{"functionCall":{"id":"call_replay_1","name":"read_file","args":{"path":"a.txt"}},"thoughtSignature":"` + replayedSig + `"}]},"finishReason":"STOP"}]}}`
					if streaming {
						w.Header().Set("Content-Type", "text/event-stream")
						_, _ = w.Write([]byte("data: " + resp + "\n\n"))
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(resp))
					return
				}
				turn2Body = body
				if mode == "count_tokens" {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"totalTokens":42}`))
					return
				}
				resp := `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"done"}]},"finishReason":"STOP"}]}}`
				if streaming {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = w.Write([]byte("data: " + resp + "\n\n"))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(resp))
			}))
			defer server.Close()

			auth := testAntigravityAuth(server.URL)
			auth.ID = "replay-expired-owner-" + mode
			auth.Metadata["project_id"] = "project-replay"
			exec := NewAntigravityExecutor(&config.Config{})
			headers := http.Header{"Session_id": []string{"sess-replay-expired-" + mode}}

			turn1Payload := []byte(`{"model":"gemini-4-carbon-high","input":[{"role":"user","content":[{"type":"input_text","text":"read a.txt"}]}]}`)
			turn1Opts := cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatOpenAIResponse,
				ResponseFormat:  sdktranslator.FormatOpenAIResponse,
				Stream:          streaming,
				Headers:         headers,
				OriginalRequest: turn1Payload,
			}
			if streaming {
				stream, errStream := exec.ExecuteStream(t.Context(), auth, cliproxyexecutor.Request{Model: "gemini-4-carbon-high", Payload: turn1Payload}, turn1Opts)
				if errStream != nil {
					t.Fatalf("turn 1 ExecuteStream() error = %v", errStream)
				}
				for chunk := range stream.Chunks {
					if chunk.Err != nil {
						t.Fatalf("turn 1 chunk error = %v", chunk.Err)
					}
				}
			} else {
				if _, errExec := exec.Execute(t.Context(), auth, cliproxyexecutor.Request{Model: "gemini-4-carbon-high", Payload: turn1Payload}, turn1Opts); errExec != nil {
					t.Fatalf("turn 1 Execute() error = %v", errExec)
				}
			}

			// Expire only the signature ownership lease while keeping the reasoning replay cache live.
			cache.ClearAntigravityCredentialSignatures()

			turn2Payload := []byte(`{"model":"gemini-4-carbon-high","input":[{"role":"user","content":[{"type":"input_text","text":"read a.txt"}]},{"type":"function_call","call_id":"call_replay_1","name":"read_file","arguments":"{\"path\":\"a.txt\"}"},{"type":"function_call_output","call_id":"call_replay_1","output":"ok"}]}`)
			turn2Opts := cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatOpenAIResponse,
				ResponseFormat:  sdktranslator.FormatOpenAIResponse,
				Stream:          streaming,
				Headers:         headers,
				OriginalRequest: turn2Payload,
			}
			switch mode {
			case "stream":
				stream, errStream := exec.ExecuteStream(t.Context(), auth, cliproxyexecutor.Request{Model: "gemini-4-carbon-high", Payload: turn2Payload}, turn2Opts)
				if errStream != nil {
					t.Fatalf("turn 2 ExecuteStream() failed after replay hit with expired ownership: %v", errStream)
				}
				for chunk := range stream.Chunks {
					if chunk.Err != nil {
						t.Fatalf("turn 2 chunk error = %v", chunk.Err)
					}
				}
			case "count_tokens":
				if _, errCT := exec.CountTokens(t.Context(), auth, cliproxyexecutor.Request{Model: "gemini-4-carbon-high", Payload: turn2Payload}, turn2Opts); errCT != nil {
					t.Fatalf("turn 2 CountTokens() failed after replay hit with expired ownership: %v", errCT)
				}
			default:
				if _, errExec := exec.Execute(t.Context(), auth, cliproxyexecutor.Request{Model: "gemini-4-carbon-high", Payload: turn2Payload}, turn2Opts); errExec != nil {
					t.Fatalf("turn 2 Execute() failed after replay hit with expired ownership: %v", errExec)
				}
			}

			if len(turn2Body) == 0 {
				t.Fatal("turn 2 request never reached upstream")
			}
			if strings.Contains(string(turn2Body), replayedSig) {
				t.Fatalf("turn 2 leaked expired replayed signature upstream: %s", turn2Body)
			}
			foundSentinel := false
			for _, content := range ojson.GetBytes(turn2Body, "request.contents").Array() {
				for _, part := range content.Get("parts").Array() {
					if part.Get("functionCall").Exists() && part.Get("thoughtSignature").String() == sentinel {
						foundSentinel = true
					}
				}
			}
			if !foundSentinel {
				t.Fatalf("expected scrubbed replayed functionCall to carry %q; body=%s", sentinel, turn2Body)
			}
		})
	}
}

func TestAntigravityFinalPayloadRejectsGeminiBypassSentinelForClaude(t *testing.T) {
	cache.ClearAntigravityCredentialSignatures()
	t.Cleanup(cache.ClearAntigravityCredentialSignatures)

	var upstreamCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"totalTokens":1}`))
	}))
	defer server.Close()

	const model = "claude-sonnet-5-5-high"
	payload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}}`)
	opts := cliproxyexecutor.Options{OriginalRequest: payload, SourceFormat: sdktranslator.FormatAntigravity}
	credential := testAntigravityAuth(server.URL)
	credential.ID = "claude-sentinel-account"
	credential.Metadata["project_id"] = "project-claude"

	for _, sentinel := range []string{
		internalsignature.GeminiSkipThoughtSignatureValidator,
		internalsignature.GeminiContextEngineeringBypass,
	} {
		t.Run(sentinel, func(t *testing.T) {
			cfg := &config.Config{Payload: config.PayloadConfig{Override: []config.PayloadRule{{
				Models: []config.PayloadModelRule{{Name: "claude-*"}},
				Params: map[string]any{"contents.0.parts.0.thoughtSignature": sentinel},
			}}}}
			exec := NewAntigravityExecutor(cfg)
			req := cliproxyexecutor.Request{Model: model, Payload: payload}
			if _, err := exec.CountTokens(t.Context(), credential, req, opts); err == nil {
				t.Fatalf("CountTokens allowed Gemini bypass sentinel %q for Claude model", sentinel)
			}
			if _, err := exec.Execute(t.Context(), credential, req, opts); err == nil {
				t.Fatalf("Execute allowed Gemini bypass sentinel %q for Claude model", sentinel)
			}
		})
	}
	if got := upstreamCalls.Load(); got != 0 {
		t.Fatalf("expected 0 upstream calls after Claude sentinel rejections, got %d", got)
	}

	// When payload override rewrites request.model from Claude to Gemini on CountTokens,
	// the final wire target is Gemini and Gemini bypass sentinels must be allowed.
	t.Run("countTokens_model_override_to_gemini_allows_sentinel", func(t *testing.T) {
		cfg := &config.Config{Payload: config.PayloadConfig{Override: []config.PayloadRule{{
			Models: []config.PayloadModelRule{{Name: "claude-*"}},
			Params: map[string]any{
				"model":                               "models/gemini-4-carbon-high",
				"contents.0.parts.0.thoughtSignature": internalsignature.GeminiSkipThoughtSignatureValidator,
			},
		}}}}
		exec := NewAntigravityExecutor(cfg)
		req := cliproxyexecutor.Request{Model: model, Payload: payload}
		if _, err := exec.CountTokens(t.Context(), credential, req, opts); err != nil {
			t.Fatalf("CountTokens with request.model overridden to Gemini rejected Gemini bypass sentinel: %v", err)
		}
		if got := upstreamCalls.Load(); got != 1 {
			t.Fatalf("expected 1 upstream call for Gemini-overridden CountTokens, got %d", got)
		}
	})
}
