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
		contents := doc.Get("request.contents").Array()
		if len(contents) != 1 {
			t.Fatalf("contents length = %d, want 1 after dropping emptied Claude model turn and merging adjacent user turns; body=%s", len(contents), out)
		}
		if got := contents[0].Get("role").String(); got != "user" {
			t.Fatalf("merged turn role = %q, want user; body=%s", got, out)
		}
		if got := contents[0].Get("parts.0.text").String(); got != "hello" {
			t.Fatalf("merged parts.0.text = %q, want hello; body=%s", got, out)
		}
		if got := contents[0].Get("parts.1.text").String(); got != "next" {
			t.Fatalf("merged parts.1.text = %q, want next; body=%s", got, out)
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

func TestScrubForeignAntigravityThoughtSignaturesMergesAdjacentUserTurnsForAnthropicAliases(t *testing.T) {
	cache.ClearAntigravityCredentialSignatures()
	t.Cleanup(cache.ClearAntigravityCredentialSignatures)

	foreignClaudeSig := signaturetest.AntigravityCAQSWithChannel(29)
	sentinel := internalsignature.GeminiSkipThoughtSignatureValidator

	for _, model := range []string{"claude-sonnet-5-5-high", "fable-1-high", "opus-4-6", "sonnet-4-6", "haiku-4-5"} {
		t.Run(model, func(t *testing.T) {
			raw := []byte(`{
				"request": {
					"contents": [
						{"role": "user", "parts": [{"text": "turn 1"}]},
						{"role": "model", "parts": [{"text": "foreign thought 1", "thought": true, "thoughtSignature": "` + foreignClaudeSig + `"}]},
						{"role": "user", "parts": [{"functionResponse": {"id": "call-1", "name": "read", "response": {"ok": true}}}]},
						{"role": "model", "parts": [{"text": "foreign thought 2", "thought": true, "thoughtSignature": "` + foreignClaudeSig + `"}]},
						{"role": "user", "parts": [{"text": "turn 3"}]},
						{"role": "model", "parts": [{"text": "surviving answer"}]},
						{"role": "user", "parts": [{"text": "turn 4"}]}
					]
				}
			}`)
			doc := ojson.NewDoc(raw)
			ScrubForeignAntigravityThoughtSignaturesForScopeDoc(context.Background(), doc, "scope-b", model, true)
			out := doc.String()
			if strings.Contains(out, foreignClaudeSig) {
				t.Fatalf("model %q leaked foreign signature: %s", model, out)
			}
			if strings.Contains(out, sentinel) {
				t.Fatalf("model %q unexpectedly received Gemini bypass sentinel: %s", model, out)
			}

			contents := doc.Get("request.contents").Array()
			if len(contents) != 3 {
				t.Fatalf("model %q contents len = %d, want 3 ([merged user, model, user]); body=%s", model, len(contents), out)
			}
			if contents[0].Get("role").String() != "user" ||
				contents[1].Get("role").String() != "model" ||
				contents[2].Get("role").String() != "user" {
				t.Fatalf("model %q roles did not alternate: %s", model, out)
			}
			mergedParts := contents[0].Get("parts").Array()
			if len(mergedParts) != 3 {
				t.Fatalf("model %q merged user parts len = %d, want 3; body=%s", model, len(mergedParts), out)
			}
			if mergedParts[0].Get("text").String() != "turn 1" ||
				mergedParts[1].Get("functionResponse.id").String() != "call-1" ||
				mergedParts[2].Get("text").String() != "turn 3" {
				t.Fatalf("model %q merged user parts order mismatch: %s", model, out)
			}
			if contents[1].Get("parts.0.text").String() != "surviving answer" ||
				contents[2].Get("parts.0.text").String() != "turn 4" {
				t.Fatalf("model %q trailing turns mutated unexpectedly: %s", model, out)
			}
		})
	}

	t.Run("multiple_runs_and_duplicate_or_missing_parts_preserve_order", func(t *testing.T) {
		raw := []byte(`{
			"request": {
				"contents": [
					{"role": "user", "parts": [{"text": "stale"}], "parts": [{"text": "run1-a"}]},
					{"role": "model", "parts": [{"text": "drop 1", "thought": true, "thoughtSignature": "` + foreignClaudeSig + `"}]},
					{"role": "user", "parts": [{"text": "run1-b"}]},
					{"role": "model", "parts": [{"text": "keep middle"}]},
					{"role": "user"},
					{"role": "model", "parts": [{"text": "drop 2", "thought": true, "thoughtSignature": "` + foreignClaudeSig + `"}]},
					{"role": "user", "parts": [{"text": "run2-a"}]},
					{"role": "model", "parts": [{"text": "drop 3", "thought": true, "thoughtSignature": "` + foreignClaudeSig + `"}]},
					{"role": "user", "parts": [{"text": "run2-b"}]}
				]
			}
		}`)
		doc := ojson.NewDoc(raw)
		ScrubForeignAntigravityThoughtSignaturesForScopeDoc(context.Background(), doc, "scope-b", "opus-4-6", true)
		out := doc.String()
		contents := doc.Get("request.contents").Array()
		if len(contents) != 3 {
			t.Fatalf("contents len = %d, want 3 ([run1, model, run2]); body=%s", len(contents), out)
		}
		run1Parts := contents[0].Get("parts").Array()
		if len(run1Parts) != 2 || run1Parts[0].Get("text").String() != "run1-a" || run1Parts[1].Get("text").String() != "run1-b" {
			t.Fatalf("run1 parts = %s, want [run1-a, run1-b]; body=%s", contents[0].Get("parts").Raw, out)
		}
		if contents[1].Get("role").String() != "model" || contents[1].Get("parts.0.text").String() != "keep middle" {
			t.Fatalf("middle model turn mutated unexpectedly: %s", out)
		}
		run2Parts := contents[2].Get("parts").Array()
		if len(run2Parts) != 2 || run2Parts[0].Get("text").String() != "run2-a" || run2Parts[1].Get("text").String() != "run2-b" {
			t.Fatalf("run2 parts = %s, want [run2-a, run2-b]; body=%s", contents[2].Get("parts").Raw, out)
		}
	})
}

func TestScrubForeignAntigravityThoughtSignaturesNonFailoverScrubsUnverified(t *testing.T) {
	cache.ClearAntigravityCredentialSignatures()
	t.Cleanup(cache.ClearAntigravityCredentialSignatures)

	unverifiedGeminiSig := signaturetest.GeminiTinkEnvelope(0x31)
	ownedGeminiSig := signaturetest.GeminiTinkEnvelope(0x32)
	unverifiedClaudeSig := signaturetest.AntigravityCAQSWithChannel(31)
	sentinel := internalsignature.GeminiSkipThoughtSignatureValidator

	cache.RecordAntigravityCredentialSignature("scope-a", ownedGeminiSig)

	t.Run("gemini scrubs unverified while preserving owned and untouched turns", func(t *testing.T) {
		raw := []byte(`{
			"request": {
				"contents": [
					{"role": "user", "parts": [{"text": "turn 1"}]},
					{"role": "model", "parts": [{"functionCall": {"id": "c1", "name": "read", "args": {}}, "thoughtSignature": "` + unverifiedGeminiSig + `"}]},
					{"role": "user", "parts": [{"functionResponse": {"id": "c1", "name": "read", "response": {"ok": true}}}]},
					{"role": "model", "parts": [{"functionCall": {"id": "c2", "name": "write", "args": {}}, "thoughtSignature": "` + ownedGeminiSig + `"}]},
					{"role": "user", "parts": [{"functionResponse": {"id": "c2", "name": "write", "response": {"ok": true}}}]},
					{"role": "model", "parts": [{"functionCall": {"id": "c3", "name": "stat", "args": {}}}]},
					{"role": "user", "parts": [{"functionResponse": {"id": "c3", "name": "stat", "response": {"ok": true}}}]}
				]
			}
		}`)
		doc := ojson.NewDoc(raw)
		ScrubForeignAntigravityThoughtSignaturesForScopeDoc(context.Background(), doc, "scope-a", "gemini-4-carbon-high", false)
		out := doc.String()
		if strings.Contains(out, unverifiedGeminiSig) {
			t.Fatalf("unverified Gemini signature was not scrubbed: %s", out)
		}
		if got := doc.Get("request.contents.1.parts.0.thoughtSignature").String(); got != sentinel {
			t.Fatalf("unverified functionCall signature = %q, want %q", got, sentinel)
		}
		if got := doc.Get("request.contents.3.parts.0.thoughtSignature").String(); got != ownedGeminiSig {
			t.Fatalf("owned signature altered: got %q, want %q", got, ownedGeminiSig)
		}
		if doc.Get("request.contents.5.parts.0.thoughtSignature").Exists() {
			t.Fatalf("unsigned turn without unowned signatures was unexpectedly mutated: %s", out)
		}
		if !AntigravityRequestSignaturesOwned(context.Background(), doc, "scope-a") {
			t.Fatalf("scrubbed payload failed ownership verification: %s", out)
		}
	})

	t.Run("claude drops unverified thought block and merges user turns", func(t *testing.T) {
		raw := []byte(`{
			"request": {
				"contents": [
					{"role": "user", "parts": [{"text": "a"}]},
					{"role": "model", "parts": [{"thought": true, "text": "stale", "thoughtSignature": "` + unverifiedClaudeSig + `"}]},
					{"role": "user", "parts": [{"text": "b"}]}
				]
			}
		}`)
		doc := ojson.NewDoc(raw)
		ScrubForeignAntigravityThoughtSignaturesForScopeDoc(context.Background(), doc, "scope-a", "claude-opus-5-5-high", false)
		out := doc.String()
		if strings.Contains(out, unverifiedClaudeSig) || strings.Contains(out, sentinel) {
			t.Fatalf("scrubbed Claude payload leaked signature or sentinel: %s", out)
		}
		if len(doc.Get("request.contents").Array()) != 1 {
			t.Fatalf("expected merged user turn after dropping unverified Claude thought turn: %s", out)
		}
		if !AntigravityRequestSignaturesOwned(context.Background(), doc, "scope-a") {
			t.Fatalf("scrubbed Claude payload failed ownership verification: %s", out)
		}
	})

	t.Run("systemInstruction and system_instruction scrub unverified signatures while preserving text", func(t *testing.T) {
		raw := []byte(`{
			"request": {
				"systemInstruction": {"parts": [{"text": "stale", "thoughtSignature": "` + unverifiedGeminiSig + `"}]},
				"systemInstruction": {"parts": [{"text": "keep camel", "thoughtSignature": "` + unverifiedGeminiSig + `"}]},
				"system_instruction": {"parts": [{"text": "keep snake", "extraContent": {"google": {"thought_signature": "` + unverifiedGeminiSig + `"}}}]},
				"contents": [{"role": "user", "parts": [{"text": "hello"}]}]
			}
		}`)
		doc := ojson.NewDoc(raw)
		ScrubForeignAntigravityThoughtSignaturesForScopeDoc(context.Background(), doc, "scope-a", "gemini-4-carbon-high", false)
		out := doc.String()
		if strings.Contains(out, unverifiedGeminiSig) {
			t.Fatalf("systemInstruction unverified signature was not scrubbed: %s", out)
		}
		if strings.Contains(out, sentinel) {
			t.Fatalf("systemInstruction must not receive Gemini functionCall bypass sentinel: %s", out)
		}
		if got := doc.Get("request.systemInstruction.parts.0.text").String(); got != "keep camel" {
			t.Fatalf("systemInstruction text = %q, want keep camel; body=%s", got, out)
		}
		if got := doc.Get("request.system_instruction.parts.0.text").String(); got != "keep snake" {
			t.Fatalf("system_instruction text = %q, want keep snake; body=%s", got, out)
		}
		if !AntigravityRequestSignaturesOwned(context.Background(), doc, "scope-a") {
			t.Fatalf("scrubbed systemInstruction payload failed ownership verification: %s", out)
		}
	})
}
