package helps

import (
	"context"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/cache"
	internalsignature "github.com/router-for-me/CLIProxyAPI/v8/internal/signature"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/signature/signaturetest"
)

func TestScrubForeignAntigravityThoughtSignaturesDuplicateParentKeys(t *testing.T) {
	cache.ClearAntigravityCredentialSignatures()
	t.Cleanup(cache.ClearAntigravityCredentialSignatures)

	foreignGeminiSig1 := signaturetest.GeminiTinkEnvelope(0x21)
	foreignGeminiSig2 := signaturetest.GeminiTinkEnvelope(0x22)
	for _, sig := range []string{foreignGeminiSig1, foreignGeminiSig2} {
		if !internalsignature.IsValidGeminiThoughtSignature(sig, internalsignature.GeminiThoughtSignatureValidationOptions{RequireKnownEnvelope: true}) {
			t.Fatalf("expected valid Gemini Tink envelope fixture, got %q", sig)
		}
	}
	foreignClaudeSig1 := signaturetest.AntigravityCAQSWithChannel(21)
	foreignClaudeSig2 := signaturetest.AntigravityCAQSWithChannel(22)
	sentinel := internalsignature.GeminiSkipThoughtSignatureValidator

	t.Run("gemini duplicate parts and duplicate functionCall keys", func(t *testing.T) {
		raw := []byte(`{
			"request": {
				"contents": [
					{"role": "user", "parts": [{"text": "run"}]},
					{
						"role": "model",
						"parts": [{"text": "decoy", "thoughtSignature": "` + foreignGeminiSig1 + `"}],
						"parts": [
							{
								"functionCall": {"id": "call-1", "name": "read", "args": {}},
								"functionCall": {"id": "call-1", "name": "read", "args": {"path": "/a"}, "thoughtSignature": "` + foreignGeminiSig2 + `"},
								"extra_content": {"google": {"thought_signature": "` + foreignGeminiSig1 + `"}},
								"extra_content": {"google": {"thought_signature": "` + foreignGeminiSig2 + `", "keep": "ok"}}
							}
						]
					},
					{"role": "user", "parts": [{"functionResponse": {"id": "call-1", "name": "read", "response": {"ok": true}}}]}
				]
			}
		}`)
		doc := ojson.NewDoc(raw)
		ScrubForeignAntigravityThoughtSignaturesForScopeDoc(context.Background(), doc, "scope-b", "gemini-4-carbon-high", true)
		out := doc.String()
		if strings.Contains(out, foreignGeminiSig1) || strings.Contains(out, foreignGeminiSig2) {
			t.Fatalf("scrubbed Gemini payload leaked foreign signature across duplicate parent keys: %s", out)
		}
		if got := doc.Get("request.contents.1.parts.0.thoughtSignature").String(); got != sentinel {
			t.Fatalf("first functionCall thoughtSignature = %q, want %q; body=%s", got, sentinel, out)
		}
		if got := doc.Get("request.contents.1.parts.0.functionCall.args.path").String(); got != "/a" {
			t.Fatalf("surviving functionCall args.path = %q, want /a; body=%s", got, out)
		}
		if got := doc.Get("request.contents.1.parts.0.extra_content.google.keep").String(); got != "ok" {
			t.Fatalf("extra_content.google.keep = %q, want ok; body=%s", got, out)
		}
	})

	t.Run("claude duplicate parts with foreign thought block drops turn cleanly", func(t *testing.T) {
		raw := []byte(`{
			"request": {
				"contents": [
					{"role": "user", "parts": [{"text": "hello"}]},
					{
						"role": "model",
						"parts": [{"text": "shadowed decoy", "thoughtSignature": "` + foreignClaudeSig1 + `"}],
						"parts": [
							{"text": "secret reasoning", "thought": true, "thoughtSignature": "` + foreignClaudeSig2 + `"}
						]
					},
					{"role": "user", "parts": [{"text": "next"}]}
				]
			}
		}`)
		doc := ojson.NewDoc(raw)
		ScrubForeignAntigravityThoughtSignaturesForScopeDoc(context.Background(), doc, "scope-b", "claude-sonnet-5-5-high", true)
		out := doc.String()
		if strings.Contains(out, foreignClaudeSig1) || strings.Contains(out, foreignClaudeSig2) {
			t.Fatalf("scrubbed Claude payload leaked foreign signature across duplicate parts: %s", out)
		}
		if strings.Contains(out, sentinel) {
			t.Fatalf("Claude scrubbing must never inject Gemini bypass sentinel: %s", out)
		}
		if got := len(doc.Get("request.contents").Array()); got != 2 {
			t.Fatalf("contents length = %d, want 2 after dropping emptied Claude model turn; body=%s", got, out)
		}
	})

	t.Run("non-failover scrubs known foreign signature while preserving owned signature", func(t *testing.T) {
		sigA := signaturetest.GeminiTinkEnvelope(0x23)
		sigB := signaturetest.GeminiTinkEnvelope(0x24)
		for _, sig := range []string{sigA, sigB} {
			if !internalsignature.IsValidGeminiThoughtSignature(sig, internalsignature.GeminiThoughtSignatureValidationOptions{RequireKnownEnvelope: true}) {
				t.Fatalf("expected valid Gemini Tink envelope fixture, got %q", sig)
			}
		}
		cache.RecordAntigravityCredentialSignature("scope-a", sigA)
		cache.RecordAntigravityCredentialSignature("scope-b", sigB)

		raw := []byte(`{
			"request": {
				"contents": [
					{"role": "user", "parts": [{"text": "turn 1"}]},
					{"role": "model", "parts": [{"functionCall": {"id": "c1", "name": "read", "args": {}}, "thoughtSignature": "` + sigA + `"}]},
					{"role": "user", "parts": [{"functionResponse": {"id": "c1", "name": "read", "response": {"ok": true}}}]},
					{"role": "model", "parts": [{"functionCall": {"id": "c2", "name": "write", "args": {}}, "thoughtSignature": "` + sigB + `"}]},
					{"role": "user", "parts": [{"functionResponse": {"id": "c2", "name": "write", "response": {"ok": true}}}]}
				]
			}
		}`)
		doc := ojson.NewDoc(raw)
		// Deliberately forceFailover=false (simulating non-affinity Turn 3 on Account B).
		ScrubForeignAntigravityThoughtSignaturesForScopeDoc(context.Background(), doc, "scope-b", "gemini-4-carbon-high", false)
		out := doc.String()
		if strings.Contains(out, sigA) {
			t.Fatalf("non-failover request leaked Account A signature to Account B: %s", out)
		}
		if got := doc.Get("request.contents.1.parts.0.thoughtSignature").String(); got != sentinel {
			t.Fatalf("Turn 1 foreign functionCall signature = %q, want %q", got, sentinel)
		}
		if got := doc.Get("request.contents.3.parts.0.thoughtSignature").String(); got != sigB {
			t.Fatalf("Turn 2 Account B own signature was altered: got %q, want %q", got, sigB)
		}
	})

	t.Run("mixed payload with request object and top-level contents scrubs both containers for gemini", func(t *testing.T) {
		raw := []byte(`{
			"request": {
				"labels": {"env": "test"},
				"contents": [
					{"role": "user", "parts": [{"text": "nested"}]},
					{"role": "model", "parts": [{"functionCall": {"id": "cn1", "name": "read", "args": {}}, "thoughtSignature": "` + foreignGeminiSig1 + `"}]}
				]
			},
			"contents": [
				{"role": "user", "parts": [{"text": "top-level"}]},
				{"role": "model", "parts": [{"functionCall": {"id": "ct1", "name": "write", "args": {}}, "thoughtSignature": "` + foreignGeminiSig2 + `"}]}
			]
		}`)
		doc := ojson.NewDoc(raw)
		ScrubForeignAntigravityThoughtSignaturesForScopeDoc(context.Background(), doc, "scope-b", "gemini-4-carbon-high", true)
		out := doc.String()
		if strings.Contains(out, foreignGeminiSig1) || strings.Contains(out, foreignGeminiSig2) {
			t.Fatalf("mixed Gemini payload leaked foreign signature: %s", out)
		}
		if got := doc.Get("request.contents.1.parts.0.thoughtSignature").String(); got != sentinel {
			t.Fatalf("request.contents sentinel = %q, want %q; body=%s", got, sentinel, out)
		}
		if got := doc.Get("contents.1.parts.0.thoughtSignature").String(); got != sentinel {
			t.Fatalf("top-level contents sentinel = %q, want %q; body=%s", got, sentinel, out)
		}
	})

	t.Run("mixed payload with request labels only and top-level contents scrubs top-level for gemini and claude", func(t *testing.T) {
		geminiRaw := []byte(`{
			"request": {"labels": {}},
			"contents": [
				{"role": "user", "parts": [{"text": "go"}]},
				{"role": "model", "parts": [{"functionCall": {"id": "c1", "name": "read", "args": {}}, "thoughtSignature": "` + foreignGeminiSig1 + `"}]}
			]
		}`)
		gDoc := ojson.NewDoc(geminiRaw)
		ScrubForeignAntigravityThoughtSignaturesForScopeDoc(context.Background(), gDoc, "scope-b", "gemini-4-carbon-high", true)
		gOut := gDoc.String()
		if strings.Contains(gOut, foreignGeminiSig1) {
			t.Fatalf("mixed Gemini payload with request.labels leaked top-level signature: %s", gOut)
		}
		if got := gDoc.Get("contents.1.parts.0.thoughtSignature").String(); got != sentinel {
			t.Fatalf("mixed Gemini top-level contents thoughtSignature = %q, want %q; body=%s", got, sentinel, gOut)
		}

		claudeRaw := []byte(`{
			"request": {"labels": {}},
			"contents": [
				{"role": "user", "parts": [{"text": "go"}]},
				{"role": "model", "parts": [
					{"text": "hidden thought", "thought": true, "thoughtSignature": "` + foreignClaudeSig1 + `"},
					{"text": "visible answer", "thoughtSignature": "` + foreignClaudeSig2 + `"}
				]}
			]
		}`)
		cDoc := ojson.NewDoc(claudeRaw)
		ScrubForeignAntigravityThoughtSignaturesForScopeDoc(context.Background(), cDoc, "scope-b", "claude-sonnet-5-5-high", true)
		cOut := cDoc.String()
		if strings.Contains(cOut, foreignClaudeSig1) || strings.Contains(cOut, foreignClaudeSig2) {
			t.Fatalf("mixed Claude payload with request.labels leaked top-level signature: %s", cOut)
		}
		if strings.Contains(cOut, sentinel) {
			t.Fatalf("mixed Claude payload unexpectedly received Gemini sentinel: %s", cOut)
		}
		if strings.Contains(cOut, "hidden thought") {
			t.Fatalf("mixed Claude payload retained foreign thinking block: %s", cOut)
		}
		if got := cDoc.Get("contents.1.parts.0.text").String(); got != "visible answer" {
			t.Fatalf("mixed Claude surviving part = %q, want visible answer; body=%s", got, cOut)
		}
	})
}
