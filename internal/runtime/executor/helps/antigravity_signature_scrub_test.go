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

func TestCollectAntigravityPartThoughtSignaturesToolNestedPartsAndTypes(t *testing.T) {
	cache.ClearAntigravityCredentialSignatures()
	t.Cleanup(cache.ClearAntigravityCredentialSignatures)

	foreignSig1 := signaturetest.GeminiTinkEnvelope(0x41)
	foreignSig2 := signaturetest.GeminiTinkEnvelope(0x42)
	foreignSig3 := signaturetest.GeminiTinkEnvelope(0x43)
	foreignSig4 := signaturetest.GeminiTinkEnvelope(0x44)
	foreignSig5 := signaturetest.GeminiTinkEnvelope(0x45)
	foreignSig6 := signaturetest.GeminiTinkEnvelope(0x46)

	t.Run("scans_and_scrubs_toolCall_toolResponse_and_nested_functionResponse_parts", func(t *testing.T) {
		part := ojson.Parse(`{
			"toolCall": {"id": "tc-1", "thoughtSignature": "` + foreignSig1 + `"},
			"tool_call": {"id": "tc-2", "thought_signature": "` + foreignSig2 + `"},
			"toolResponse": {"id": "tr-1", "thoughtSignature": "` + foreignSig3 + `"},
			"tool_response": {"id": "tr-2", "thought_signature": "` + foreignSig4 + `"},
			"functionResponse": {
				"name": "read",
				"response": {"ok": true},
				"parts": [{"inlineData": {"mimeType": "image/png", "data": "QUJD"}, "thoughtSignature": "` + foreignSig5 + `"}]
			},
			"function_response": {
				"name": "read",
				"response": {"ok": true},
				"parts": [{"extra_content": {"google": {"thought_signature": "` + foreignSig6 + `"}}}]
			}
		}`)
		sigs, hasAnyKey, hasNonCanonicalOrDup := collectAntigravityPartThoughtSignatures(part)
		if !hasAnyKey || !hasNonCanonicalOrDup {
			t.Fatalf("expected hasAnyKey=true and hasNonCanonicalOrDup=true, got (%v, %v)", hasAnyKey, hasNonCanonicalOrDup)
		}
		gotSet := make(map[string]struct{}, len(sigs))
		for _, s := range sigs {
			gotSet[s] = struct{}{}
		}
		for _, want := range []string{foreignSig1, foreignSig2, foreignSig3, foreignSig4, foreignSig5, foreignSig6} {
			if _, ok := gotSet[want]; !ok {
				t.Fatalf("missing collected signature %q in %v", want, sigs)
			}
		}

		raw := []byte(`{"request":{"contents":[` +
			`{"role":"model","parts":[{"toolCall":{"id":"tc-1","thoughtSignature":"` + foreignSig1 + `"}},{"tool_call":{"id":"tc-2","thought_signature":"` + foreignSig2 + `"}}]},` +
			`{"role":"user","parts":[{"toolResponse":{"id":"tr-1","thoughtSignature":"` + foreignSig3 + `"}},{"tool_response":{"id":"tr-2","thought_signature":"` + foreignSig4 + `"}},` +
			`{"functionResponse":{"name":"read","response":{"ok":true},"parts":[{"inlineData":{"mimeType":"image/png","data":"QUJD"},"thoughtSignature":"` + foreignSig5 + `"}]}},` +
			`{"function_response":{"name":"read","response":{"ok":true},"parts":[{"text":"nested","extra_content":{"google":{"thought_signature":"` + foreignSig6 + `"}}}]}}]}]}}`)
		doc := ojson.NewDoc(raw)
		if AntigravityRequestSignaturesOwned(context.Background(), doc, "scope-a") {
			t.Fatal("expected unowned nested toolCall/toolResponse/functionResponse.parts signatures to fail ownership check")
		}
		ScrubForeignAntigravityThoughtSignaturesForScopeDoc(context.Background(), doc, "scope-a", "gemini-4-carbon-high", false)
		out := doc.String()
		for _, sig := range []string{foreignSig1, foreignSig2, foreignSig3, foreignSig4, foreignSig5, foreignSig6} {
			if strings.Contains(out, sig) {
				t.Fatalf("scrubbed payload leaked nested signature %q: %s", sig, out)
			}
		}
		if !AntigravityRequestSignaturesOwned(context.Background(), doc, "scope-a") {
			t.Fatalf("scrubbed payload still failed ownership verification: %s", out)
		}
		if got := doc.Get("request.contents.1.parts.2.functionResponse.parts.0.inlineData.data").String(); got != "QUJD" {
			t.Fatalf("functionResponse.parts inlineData was lost: got %q; body=%s", got, out)
		}
		if strings.Contains(out, internalsignature.GeminiSkipThoughtSignatureValidator) {
			t.Fatalf("toolCall/toolResponse scrubbing must not inject Gemini functionCall bypass sentinel: %s", out)
		}

		dupNestedRaw := []byte(`{"request":{"contents":[{"role":"user","parts":[{"functionResponse":{"name":"read","response":{"ok":true},"parts":[{"text":"stale","thoughtSignature":"` + foreignSig5 + `"}],"parts":[{"inlineData":{"mimeType":"image/png","data":"QUJD"}}]}}]}]}}`)
		dupDoc := ojson.NewDoc(dupNestedRaw)
		ScrubForeignAntigravityThoughtSignaturesForScopeDoc(context.Background(), dupDoc, "scope-a", "gemini-4-carbon-high", false)
		if strings.Contains(dupDoc.String(), foreignSig5) {
			t.Fatalf("duplicate functionResponse.parts leaked earlier foreign signature: %s", dupDoc.String())
		}
		if !AntigravityRequestSignaturesOwned(context.Background(), dupDoc, "scope-a") {
			t.Fatalf("scrubbed duplicate functionResponse.parts failed ownership verification: %s", dupDoc.String())
		}
	})

	t.Run("scrubs_nested_functionResponse_parts_per_child_without_hoisting_owned_sig_to_parent", func(t *testing.T) {
		ownedClaudeSig := signaturetest.AntigravityCAQSWithChannel(41)
		foreignClaudeSig := signaturetest.AntigravityCAQSWithChannel(42)
		cache.RecordAntigravityCredentialSignature("scope-claude", ownedClaudeSig)

		raw := []byte(`{"model":"claude-sonnet-5-5-high","request":{"contents":[{"role":"user","parts":[` +
			`{"functionResponse":{"name":"read","response":{"ok":true},"parts":[` +
			`{"text":"owned-child","thoughtSignature":"` + ownedClaudeSig + `"},` +
			`{"text":"foreign-child","thoughtSignature":"` + foreignClaudeSig + `"}` +
			`]}}]}]}}`)
		doc := ojson.NewDoc(raw)
		ScrubForeignAntigravityThoughtSignaturesForScopeDoc(context.Background(), doc, "scope-claude", "claude-sonnet-5-5-high", false)
		out := doc.String()

		if strings.Contains(out, foreignClaudeSig) {
			t.Fatalf("foreign child signature was not scrubbed: %s", out)
		}
		if doc.Get("request.contents.0.parts.0.thoughtSignature").Exists() {
			t.Fatalf("owned child signature must not be hoisted onto outer parent part: %s", out)
		}
		if got := doc.Get("request.contents.0.parts.0.functionResponse.parts.0.thoughtSignature").String(); got != ownedClaudeSig {
			t.Fatalf("owned child signature = %q, want %q preserved in place; body=%s", got, ownedClaudeSig, out)
		}
		if doc.Get("request.contents.0.parts.0.functionResponse.parts.1.thoughtSignature").Exists() {
			t.Fatalf("foreign child signature field was not deleted: %s", out)
		}
		if !AntigravityRequestSignaturesOwnedForModel(context.Background(), doc, "scope-claude", "claude-sonnet-5-5-high") {
			t.Fatalf("scrubbed payload failed ownership verification: %s", out)
		}

		// Duplicate parts keys where the first array is empty and the last array
		// mixes owned and foreign signatures must collapse to the last array before scrubbing.
		dupPartsRaw := []byte(`{"model":"claude-sonnet-5-5-high","request":{"contents":[{"role":"user","parts":[` +
			`{"functionResponse":{"name":"read","response":{"ok":true},"parts":[],"parts":[` +
			`{"text":"owned-child","thoughtSignature":"` + ownedClaudeSig + `"},` +
			`{"text":"foreign-child","thoughtSignature":"` + foreignClaudeSig + `"}` +
			`]}}]}]}}`)
		dupPartsDoc := ojson.NewDoc(dupPartsRaw)
		ScrubForeignAntigravityThoughtSignaturesForScopeDoc(context.Background(), dupPartsDoc, "scope-claude", "claude-sonnet-5-5-high", false)
		dupPartsOut := dupPartsDoc.String()
		if strings.Contains(dupPartsOut, foreignClaudeSig) {
			t.Fatalf("foreign signature in trailing duplicate parts was not scrubbed: %s", dupPartsOut)
		}
		if dupPartsDoc.Get("request.contents.0.parts.0.thoughtSignature").Exists() {
			t.Fatalf("owned child signature must not be hoisted onto parent on duplicate parts: %s", dupPartsOut)
		}
		if got := dupPartsDoc.Get("request.contents.0.parts.0.functionResponse.parts.0.thoughtSignature").String(); got != ownedClaudeSig {
			t.Fatalf("duplicate parts owned child signature = %q, want %q; body=%s", got, ownedClaudeSig, dupPartsOut)
		}
		if !AntigravityRequestSignaturesOwnedForModel(context.Background(), dupPartsDoc, "scope-claude", "claude-sonnet-5-5-high") {
			t.Fatalf("scrubbed duplicate parts payload failed ownership verification: %s", dupPartsOut)
		}

		// Duplicate functionResponse keys where the first object is clean and the last
		// object carries mixed owned and foreign nested parts must also collapse cleanly.
		dupRespRaw := []byte(`{"model":"claude-sonnet-5-5-high","request":{"contents":[{"role":"user","parts":[` +
			`{"functionResponse":{"name":"clean","parts":[]},"functionResponse":{"name":"read","response":{"ok":true},"parts":[` +
			`{"text":"owned-child","thoughtSignature":"` + ownedClaudeSig + `"},` +
			`{"text":"foreign-child","thoughtSignature":"` + foreignClaudeSig + `"}` +
			`]}}]}]}}`)
		dupRespDoc := ojson.NewDoc(dupRespRaw)
		ScrubForeignAntigravityThoughtSignaturesForScopeDoc(context.Background(), dupRespDoc, "scope-claude", "claude-sonnet-5-5-high", false)
		dupRespOut := dupRespDoc.String()
		if strings.Contains(dupRespOut, foreignClaudeSig) {
			t.Fatalf("foreign signature in trailing duplicate functionResponse was not scrubbed: %s", dupRespOut)
		}
		if got := dupRespDoc.Get("request.contents.0.parts.0.functionResponse.parts.0.thoughtSignature").String(); got != ownedClaudeSig {
			t.Fatalf("duplicate functionResponse owned child signature = %q, want %q; body=%s", got, ownedClaudeSig, dupRespOut)
		}
		if !AntigravityRequestSignaturesOwnedForModel(context.Background(), dupRespDoc, "scope-claude", "claude-sonnet-5-5-high") {
			t.Fatalf("scrubbed duplicate functionResponse payload failed ownership verification: %s", dupRespOut)
		}
	})

	t.Run("enforces_nested_parts_depth_limit_and_fails_closed_when_exceeded", func(t *testing.T) {
		buildNestedPayload := func(levels int, leafSig string) []byte {
			leaf := `{"text":"leaf"}`
			if leafSig != "" {
				leaf = `{"text":"leaf","thoughtSignature":"` + leafSig + `"}`
			}
			cur := leaf
			for range levels {
				cur = `{"functionResponse":{"name":"r","response":{"ok":true},"parts":[` + cur + `]}}`
			}
			return []byte(`{"request":{"contents":[{"role":"user","parts":[` + cur + `]}]}}`)
		}

		// Exactly at maxAntigravityNestedPartsDepth: scanned, scrubbed, and passes ownership.
		atLimitDoc := ojson.NewDoc(buildNestedPayload(maxAntigravityNestedPartsDepth, foreignSig1))
		if AntigravityRequestSignaturesOwned(context.Background(), atLimitDoc, "scope-a") {
			t.Fatal("expected unowned signature at exact depth limit to fail ownership check")
		}
		ScrubForeignAntigravityThoughtSignaturesForScopeDoc(context.Background(), atLimitDoc, "scope-a", "gemini-4-carbon-high", false)
		if strings.Contains(atLimitDoc.String(), foreignSig1) {
			t.Fatalf("unowned signature at exact depth limit was not scrubbed: %s", atLimitDoc.String())
		}
		if !AntigravityRequestSignaturesOwned(context.Background(), atLimitDoc, "scope-a") {
			t.Fatalf("scrubbed payload at exact depth limit failed ownership verification: %s", atLimitDoc.String())
		}

		// Beyond maxAntigravityNestedPartsDepth: fails closed in ownership validation.
		overLimitWithSigDoc := ojson.NewDoc(buildNestedPayload(maxAntigravityNestedPartsDepth+1, foreignSig2))
		if AntigravityRequestSignaturesOwned(context.Background(), overLimitWithSigDoc, "scope-a") {
			t.Fatal("expected payload nested beyond depth limit with foreign signature to fail closed")
		}
		overLimitCleanDoc := ojson.NewDoc(buildNestedPayload(maxAntigravityNestedPartsDepth+1, ""))
		if AntigravityRequestSignaturesOwned(context.Background(), overLimitCleanDoc, "scope-a") {
			t.Fatal("expected payload nested beyond depth limit to fail closed instead of assuming no signatures")
		}
	})

	t.Run("ignores_non_string_thoughtSignature_values", func(t *testing.T) {
		part := ojson.Parse(`{
			"thoughtSignature": false,
			"thought_signature": 123,
			"functionCall": {"name": "read", "args": {}, "thoughtSignature": true},
			"extra_content": {"google": {"thought_signature": {"nested": "obj"}}}
		}`)
		sigs, hasAnyKey, _ := collectAntigravityPartThoughtSignatures(part)
		if !hasAnyKey {
			t.Fatal("expected hasAnyKey=true for present non-string signature keys")
		}
		if len(sigs) != 0 {
			t.Fatalf("expected non-string signature values to be ignored, got %v", sigs)
		}

		doc := ojson.NewDocString(`{"request":{"contents":[{"role":"model","parts":[{"text":"hi","thoughtSignature":false}]}]}}`)
		if !AntigravityRequestSignaturesOwned(context.Background(), doc, "scope-a") {
			t.Fatal(`non-string thoughtSignature=false must not fail ownership verification as coerced string "false"`)
		}

		RecordAntigravityResponseThoughtSignaturesForScope(context.Background(), "scope-nonstring", []byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"hi","thoughtSignature":false}]}}]}`))
		if cache.HasAntigravityCredentialSignature("scope-nonstring", "false") {
			t.Fatal("non-string thoughtSignature=false must not be recorded as string signature")
		}
	})
}

func TestRecordAntigravityResponseThoughtSignaturesJSONArray(t *testing.T) {
	cache.ClearAntigravityCredentialSignatures()
	t.Cleanup(cache.ClearAntigravityCredentialSignatures)

	sig1 := signaturetest.GeminiTinkEnvelope(0x51)
	sig2 := signaturetest.GeminiTinkEnvelope(0x52)
	arrayPayload := []byte(`[
		{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"part1","thoughtSignature":"` + sig1 + `"}]}}]}},
		{"candidates":[{"content":{"role":"model","parts":[{"toolCall":{"id":"tc-1","thoughtSignature":"` + sig2 + `"}}]}}]}
	]`)
	RecordAntigravityResponseThoughtSignaturesForScope(context.Background(), "scope-arr", arrayPayload)

	if !cache.HasAntigravityCredentialSignature("scope-arr", sig1) {
		t.Fatalf("expected sig1 from JSON array response to be recorded under scope-arr")
	}
	if !cache.HasAntigravityCredentialSignature("scope-arr", sig2) {
		t.Fatalf("expected sig2 from JSON array response to be recorded under scope-arr")
	}
}

func TestAntigravityRequestSignaturesOwnedRejectsGeminiBypassSentinelsForClaude(t *testing.T) {
	cache.ClearAntigravityCredentialSignatures()
	t.Cleanup(cache.ClearAntigravityCredentialSignatures)

	for _, sentinel := range []string{
		internalsignature.GeminiSkipThoughtSignatureValidator,
		internalsignature.GeminiContextEngineeringBypass,
		"gemini#" + internalsignature.GeminiSkipThoughtSignatureValidator,
	} {
		claudeDoc := ojson.NewDocString(`{"model":"claude-sonnet-5-5-high","request":{"contents":[{"role":"model","parts":[{"functionCall":{"name":"read","args":{}},"thoughtSignature":"` + sentinel + `"}]}]}}`)
		if AntigravityRequestSignaturesOwned(context.Background(), claudeDoc, "scope-claude") {
			t.Fatalf("expected Claude request with Gemini bypass sentinel %q to be rejected", sentinel)
		}

		modelLessDoc := ojson.NewDocString(`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"read","args":{}},"thoughtSignature":"` + sentinel + `"}]}]}`)
		if AntigravityRequestSignaturesOwnedForModel(context.Background(), modelLessDoc, "scope-claude", "opus-4-6") {
			t.Fatalf("expected explicit Claude modelName to reject Gemini bypass sentinel %q even when doc omits model", sentinel)
		}

		geminiDoc := ojson.NewDocString(`{"model":"gemini-4-carbon-high","request":{"contents":[{"role":"model","parts":[{"functionCall":{"name":"read","args":{}},"thoughtSignature":"` + sentinel + `"}]}]}}`)
		if !AntigravityRequestSignaturesOwned(context.Background(), geminiDoc, "scope-gemini") {
			t.Fatalf("expected Gemini request with bypass sentinel %q to be allowed", sentinel)
		}
		if !AntigravityRequestSignaturesOwnedForModel(context.Background(), geminiDoc, "scope-gemini", "claude-sonnet-5-5-high") {
			t.Fatalf("expected explicit Gemini model in finalized doc to override Claude fallback model for sentinel %q", sentinel)
		}

		countTokensGeminiDoc := ojson.NewDocString(`{"request":{"model":"models/gemini-4-carbon-high","contents":[{"role":"model","parts":[{"functionCall":{"name":"read","args":{}},"thoughtSignature":"` + sentinel + `"}]}]}}`)
		if !AntigravityRequestSignaturesOwnedForModel(context.Background(), countTokensGeminiDoc, "scope-gemini", "claude-sonnet-5-5-high") {
			t.Fatalf("expected request.model Gemini override to allow sentinel %q even when fallback model is Claude", sentinel)
		}
	}
}

func TestMergeAdjacentClaudeUserTurnsHandlesOmittedRole(t *testing.T) {
	cache.ClearAntigravityCredentialSignatures()
	t.Cleanup(cache.ClearAntigravityCredentialSignatures)

	foreignClaudeSig := signaturetest.AntigravityCAQSWithChannel(39)

	cases := []struct {
		name string
		raw  string
	}{
		{
			name: "omitted_role_then_explicit_user",
			raw: `{"request":{"contents":[` +
				`{"parts":[{"text":"first"}]},` +
				`{"role":"model","parts":[{"thought":true,"text":"stale","thoughtSignature":"` + foreignClaudeSig + `"}]},` +
				`{"role":"user","parts":[{"text":"second"}]}` +
				`]}}`,
		},
		{
			name: "both_omitted_role",
			raw: `{"request":{"contents":[` +
				`{"parts":[{"text":"first"}]},` +
				`{"role":"model","parts":[{"thought":true,"text":"stale","thoughtSignature":"` + foreignClaudeSig + `"}]},` +
				`{"parts":[{"text":"second"}]}` +
				`]}}`,
		},
		{
			name: "explicit_user_then_omitted_role",
			raw: `{"request":{"contents":[` +
				`{"role":"user","parts":[{"text":"first"}]},` +
				`{"role":"model","parts":[{"thought":true,"text":"stale","thoughtSignature":"` + foreignClaudeSig + `"}]},` +
				`{"parts":[{"text":"second"}]}` +
				`]}}`,
		},
		{
			name: "empty_and_duplicate_role_then_explicit_user",
			raw: `{"request":{"contents":[` +
				`{"role":"model","role":"","parts":[{"text":"first"}]},` +
				`{"role":"model","parts":[{"thought":true,"text":"stale","thoughtSignature":"` + foreignClaudeSig + `"}]},` +
				`{"role":null,"parts":[{"text":"second"}]}` +
				`]}}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc := ojson.NewDocString(tc.raw)
			ScrubForeignAntigravityThoughtSignaturesForScopeDoc(context.Background(), doc, "scope-b", "claude-sonnet-5-5-high", true)
			out := doc.String()
			contents := doc.Get("request.contents").Array()
			if len(contents) != 1 {
				t.Fatalf("contents len = %d, want 1 after merging adjacent effective user turns; body=%s", len(contents), out)
			}
			if gotRole := contents[0].Get("role").String(); gotRole != "user" {
				t.Fatalf("merged turn role = %q, want user; body=%s", gotRole, out)
			}
			parts := contents[0].Get("parts").Array()
			if len(parts) != 2 || parts[0].Get("text").String() != "first" || parts[1].Get("text").String() != "second" {
				t.Fatalf("merged parts = %s, want [first, second]; body=%s", contents[0].Get("parts").Raw, out)
			}
		})
	}

	t.Run("does_not_merge_non_user_or_malformed_role_turns", func(t *testing.T) {
		raw := `{"request":{"contents":[` +
			`{"role":"user","parts":[{"text":"first"}]},` +
			`{"role":"model","parts":[{"thought":true,"text":"stale","thoughtSignature":"` + foreignClaudeSig + `"}]},` +
			`{"role":"function","parts":[{"functionResponse":{"id":"c1","name":"read","response":{"ok":true}}}]},` +
			`{"role":false,"parts":[{"text":"bad-role"}]}` +
			`]}}`
		doc := ojson.NewDocString(raw)
		ScrubForeignAntigravityThoughtSignaturesForScopeDoc(context.Background(), doc, "scope-b", "claude-sonnet-5-5-high", true)
		if got := len(doc.Get("request.contents").Array()); got != 3 {
			t.Fatalf("contents len = %d, want 3 (function and non-string role turns must not merge into user); body=%s", got, doc.String())
		}
	})
}
