package signature

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	log "github.com/sirupsen/logrus"
	"github.com/sirupsen/logrus/hooks/test"
)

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

var benchmarkSanitizeGeminiRequestOutput []byte

func TestSanitizeGeminiRequestThoughtSignaturesPreservesGeminiSignature(t *testing.T) {
	sig := testGemini3ThoughtSignature([]byte{0x01, 0x0c, 0x39})
	input := []byte(`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"f","args":{}},"thoughtSignature":"` + sig + `"}]}]}`)

	out := SanitizeGeminiRequestThoughtSignatures(input, "contents")

	if got := ojson.GetBytes(out, "contents.0.parts.0.thoughtSignature").String(); got != sig {
		t.Fatalf("thoughtSignature = %q, want %q. Output: %s", got, sig, string(out))
	}
	if &out[0] != &input[0] {
		t.Fatal("compatible canonical signature payload was copied")
	}
}

func TestSanitizeGeminiRequestThoughtSignaturesNormalizesDuplicateCanonicalField(t *testing.T) {
	input := []byte(`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"f","args":{}},"thoughtSignature":"` + GeminiSkipThoughtSignatureValidator + `","thoughtSignature":"bad","thoughtSignature":"worse"}]}]}`)

	out := SanitizeGeminiRequestThoughtSignatures(input, "contents")

	if got := ojson.GetBytes(out, "contents.0.parts.0.thoughtSignature").String(); got != GeminiSkipThoughtSignatureValidator {
		t.Fatalf("thoughtSignature = %q, want bypass sentinel. Output: %s", got, out)
	}
	if count := strings.Count(string(out), `"thoughtSignature"`); count != 1 {
		t.Fatalf("thoughtSignature field count = %d, want 1. Output: %s", count, out)
	}
}

func TestSanitizeGeminiRequestThoughtSignaturesParallelSyntheticOnlyFirstGetsBypass(t *testing.T) {
	input := []byte(`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"first","args":{}}},{"functionCall":{"name":"second","args":{}}}]}]}`)

	out := SanitizeGeminiRequestThoughtSignatures(input, "contents")

	if got := ojson.GetBytes(out, "contents.0.parts.0.thoughtSignature").String(); got != GeminiSkipThoughtSignatureValidator {
		t.Fatalf("first call signature = %q, want bypass sentinel; output=%s", got, out)
	}
	if signature := ojson.GetBytes(out, "contents.0.parts.1.thoughtSignature"); signature.Exists() {
		t.Fatalf("second parallel call should remain unsigned; output=%s", out)
	}
}

func TestSanitizeGeminiRequestThoughtSignaturesCallAfterTextGetsBypass(t *testing.T) {
	t.Run("unsigned_calls_separated_by_text", func(t *testing.T) {
		input := []byte(`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"first","args":{}}},{"functionCall":{"name":"second","args":{}}},{"text":"more"},{"functionCall":{"name":"third","args":{}}}]}]}`)

		out := SanitizeGeminiRequestThoughtSignatures(input, "contents")

		if got := ojson.GetBytes(out, "contents.0.parts.0.thoughtSignature").String(); got != GeminiSkipThoughtSignatureValidator {
			t.Fatalf("first call signature = %q, want bypass sentinel; output=%s", got, out)
		}
		if signature := ojson.GetBytes(out, "contents.0.parts.1.thoughtSignature"); signature.Exists() {
			t.Fatalf("second parallel call should remain unsigned; output=%s", out)
		}
		if got := ojson.GetBytes(out, "contents.0.parts.3.thoughtSignature").String(); got != GeminiSkipThoughtSignatureValidator {
			t.Fatalf("call after text signature = %q, want bypass sentinel; output=%s", got, out)
		}
	})

	t.Run("bypass_signed_calls_separated_by_text", func(t *testing.T) {
		input := []byte(`{"contents":[{"role":"model","parts":[` +
			`{"functionCall":{"name":"first","args":{}},"thoughtSignature":"` + GeminiSkipThoughtSignatureValidator + `"},` +
			`{"functionCall":{"name":"second","args":{}},"thoughtSignature":"` + GeminiSkipThoughtSignatureValidator + `"},` +
			`{"text":"more"},` +
			`{"functionCall":{"name":"third","args":{}},"thoughtSignature":"` + GeminiSkipThoughtSignatureValidator + `"}]}]}`)

		out := SanitizeGeminiRequestThoughtSignatures(input, "contents")

		if got := ojson.GetBytes(out, "contents.0.parts.0.thoughtSignature").String(); got != GeminiSkipThoughtSignatureValidator {
			t.Fatalf("first call signature = %q, want bypass sentinel; output=%s", got, out)
		}
		if signature := ojson.GetBytes(out, "contents.0.parts.1.thoughtSignature"); signature.Exists() {
			t.Fatalf("second parallel call should have bypass stripped; output=%s", out)
		}
		if got := ojson.GetBytes(out, "contents.0.parts.3.thoughtSignature").String(); got != GeminiSkipThoughtSignatureValidator {
			t.Fatalf("call after text signature = %q, want bypass sentinel preserved; output=%s", got, out)
		}
	})

	t.Run("thought_part_does_not_end_parallel_group", func(t *testing.T) {
		input := []byte(`{"contents":[{"role":"model","parts":[` +
			`{"functionCall":{"name":"first","args":{}},"thoughtSignature":"` + GeminiSkipThoughtSignatureValidator + `"},` +
			`{"text":"hidden","thought":true},` +
			`{"functionCall":{"name":"second","args":{}},"thoughtSignature":"` + GeminiSkipThoughtSignatureValidator + `"}]}]}`)

		out := SanitizeGeminiRequestThoughtSignatures(input, "contents")

		if got := ojson.GetBytes(out, "contents.0.parts.0.thoughtSignature").String(); got != GeminiSkipThoughtSignatureValidator {
			t.Fatalf("first call signature = %q, want bypass sentinel; output=%s", got, out)
		}
		if signature := ojson.GetBytes(out, "contents.0.parts.2.thoughtSignature"); signature.Exists() {
			t.Fatalf("call after thought part should remain unsigned sibling; output=%s", out)
		}
	})
}

func TestSanitizeGeminiRequestThoughtSignaturesNativeParallelPreservesUnsignedSibling(t *testing.T) {
	nativeSignature := testGemini3ThoughtSignature([]byte{0x01, 0x0c, 0x39})
	input := []byte(`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"first","args":{}},"thoughtSignature":"` + nativeSignature + `"},{"functionCall":{"name":"second","args":{}}}]}]}`)

	out := SanitizeGeminiRequestThoughtSignatures(input, "contents")

	if got := ojson.GetBytes(out, "contents.0.parts.0.thoughtSignature").String(); got != nativeSignature {
		t.Fatalf("first call signature = %q, want native signature; output=%s", got, out)
	}
	if signature := ojson.GetBytes(out, "contents.0.parts.1.thoughtSignature"); signature.Exists() {
		t.Fatalf("native unsigned sibling should remain unsigned; output=%s", out)
	}
	if &out[0] != &input[0] {
		t.Fatal("already-native parallel history was copied")
	}
}

func TestSanitizeGeminiRequestThoughtSignaturesRemovesPollutedSiblingBypass(t *testing.T) {
	nativeSignature := testGemini3ThoughtSignature([]byte{0x01, 0x0c, 0x39})
	input := []byte(`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"first","args":{}},"thoughtSignature":"` + nativeSignature + `"},{"functionCall":{"name":"second","args":{}},"thoughtSignature":"` + GeminiSkipThoughtSignatureValidator + `"}]}]}`)

	out := SanitizeGeminiRequestThoughtSignatures(input, "contents")

	if got := ojson.GetBytes(out, "contents.0.parts.0.thoughtSignature").String(); got != nativeSignature {
		t.Fatalf("first call signature = %q, want native signature; output=%s", got, out)
	}
	if signature := ojson.GetBytes(out, "contents.0.parts.1.thoughtSignature"); signature.Exists() {
		t.Fatalf("polluted sibling bypass should be removed; output=%s", out)
	}
}

func TestSanitizeGeminiRequestThoughtSignaturesRemovesPrefixedSiblingBypass(t *testing.T) {
	nativeSignature := testGemini3ThoughtSignature([]byte{0x01, 0x0c, 0x39})
	for _, prefix := range []string{"gemini", "google"} {
		t.Run(prefix, func(t *testing.T) {
			input := []byte(`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"first","args":{}},"thoughtSignature":"` + nativeSignature + `"},{"functionCall":{"name":"second","args":{}},"thoughtSignature":"` + prefix + `#` + GeminiSkipThoughtSignatureValidator + `"}]}]}`)

			out := SanitizeGeminiRequestThoughtSignatures(input, "contents")

			if signature := ojson.GetBytes(out, "contents.0.parts.1.thoughtSignature"); signature.Exists() {
				t.Fatalf("prefixed sibling bypass should be removed; output=%s", out)
			}
		})
	}
}

func TestSanitizeGeminiRequestThoughtSignaturesLeavesUnsignedThoughtUnsigned(t *testing.T) {
	input := []byte(`{"contents":[{"role":"model","parts":[{"text":"hidden","thought":true}]}]}`)

	out := SanitizeGeminiRequestThoughtSignatures(input, "contents")

	if signature := ojson.GetBytes(out, "contents.0.parts.0.thoughtSignature"); signature.Exists() {
		t.Fatalf("unsigned thought should remain unsigned; output=%s", out)
	}
	if &out[0] != &input[0] {
		t.Fatal("unsigned thought payload was copied")
	}
}

func TestSanitizeGeminiRequestThoughtSignaturesReusesUnsignedFunctionResponsePayload(t *testing.T) {
	input := []byte(`{"contents":[{"role":"user","parts":[{"functionResponse":{"name":"f","response":{"result":"ok"}}}]}]}`)

	out := SanitizeGeminiRequestThoughtSignatures(input, "contents")

	if &out[0] != &input[0] {
		t.Fatal("unsigned function response payload was copied")
	}
	if string(out) != string(input) {
		t.Fatalf("payload changed:\n got: %s\nwant: %s", out, input)
	}
}

func TestSanitizeGeminiRequestThoughtSignaturesReplacesBase64UUIDFunctionCall(t *testing.T) {
	sig := testGeminiThoughtSignature([]byte("e24830a7-5cd6-42fe-998b-ee539e72b9c3"))
	input := []byte(`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"f","args":{},"thoughtSignature":"` + sig + `"}}]}]}`)

	out := SanitizeGeminiRequestThoughtSignatures(input, "contents")

	if got := ojson.GetBytes(out, "contents.0.parts.0.thoughtSignature").String(); got != GeminiSkipThoughtSignatureValidator {
		t.Fatalf("thoughtSignature = %q, want bypass sentinel. Output: %s", got, string(out))
	}
	if ojson.GetBytes(out, "contents.0.parts.0.functionCall.thoughtSignature").Exists() {
		t.Fatalf("nested functionCall thoughtSignature should be removed. Output: %s", string(out))
	}
}

func TestSanitizeGeminiRequestThoughtSignaturesLogsBypassReplacement(t *testing.T) {
	hook := newSignatureDebugHook(t)
	sig := testGeminiThoughtSignature([]byte("e24830a7-5cd6-42fe-998b-ee539e72b9c3"))
	input := []byte(`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"f","args":{},"thoughtSignature":"` + sig + `"}}]}]}`)

	out := SanitizeGeminiRequestThoughtSignatures(input, "contents")
	if got := ojson.GetBytes(out, "contents.0.parts.0.thoughtSignature").String(); got != GeminiSkipThoughtSignatureValidator {
		t.Fatalf("thoughtSignature = %q, want bypass sentinel. Output: %s", got, string(out))
	}

	entries := hook.AllEntries()
	if len(entries) != 1 || entries[0].Level != log.DebugLevel {
		t.Fatalf("expected one debug log for bypass replacement, got %v", entries)
	}
	entry := entries[0]
	if len(entry.Data) != 0 {
		t.Fatalf("sanitizer log must not rely on structured fields: %v", entry.Data)
	}
	for _, field := range []string{
		"sanitized 1 thoughtSignature",
		"action=replace_bypass",
		"part=function_call",
		"sig_type=unknown",
		`reason="missing or incompatible signature"`,
	} {
		if !strings.Contains(entry.Message, field) {
			t.Fatalf("console message omits %q: %q", field, entry.Message)
		}
	}
	assertSignatureDebugDoesNotLeak(t, hook, sig)
}

func TestSanitizeGeminiRequestThoughtSignaturesAggregatesRepeatedLogs(t *testing.T) {
	hook := newSignatureDebugHook(t)
	input := []byte(`{"contents":[
		{"role":"model","parts":[{"text":"a","thoughtSignature":"invalid_sig_1"}]},
		{"role":"model","parts":[{"text":"b","thoughtSignature":"invalid_sig_2"}]},
		{"role":"model","parts":[{"text":"c","thoughtSignature":"invalid_sig_3"}]}
	]}`)

	out := SanitizeGeminiRequestThoughtSignatures(input, "contents")

	for i := 0; i < 3; i++ {
		path := fmt.Sprintf("contents.%d.parts.0.thoughtSignature", i)
		if ojson.GetBytes(out, path).Exists() {
			t.Fatalf("expected part %d signature to be dropped, got: %s", i, string(out))
		}
	}

	entries := hook.AllEntries()
	if len(entries) != 1 {
		t.Fatalf("expected 1 aggregated debug log entry, got %d", len(entries))
	}
	entry := entries[0]
	if entry.Level != log.DebugLevel || len(entry.Data) != 0 {
		t.Fatalf("expected plain-text debug aggregate: level=%v fields=%v", entry.Level, entry.Data)
	}
	for _, field := range []string{"sanitized 3 thoughtSignatures", "action=drop", "part=model_part", "sig_type=unknown", `reason="text parts cannot carry signatures"`} {
		if !strings.Contains(entry.Message, field) {
			t.Fatalf("console message omits %q: %q", field, entry.Message)
		}
	}
	for _, sig := range []string{"invalid_sig_1", "invalid_sig_2", "invalid_sig_3"} {
		assertSignatureDebugDoesNotLeak(t, hook, sig)
	}

	hook.Reset()
	again := SanitizeGeminiRequestThoughtSignatures(out, "contents")
	if &again[0] != &out[0] || len(hook.AllEntries()) != 0 {
		t.Fatal("sanitized payload should be reused without additional logs")
	}
}

func TestSanitizeGeminiRequestThoughtSignaturesDistinguishesDetectedProviders(t *testing.T) {
	hook := newSignatureDebugHook(t)
	input := []byte(`{"contents":[
		{"role":"model","parts":[{"text":"a","thoughtSignature":"sealed.v1.demo_signature_1"}]},
		{"role":"model","parts":[{"text":"b","thoughtSignature":"sealed.v1.demo_signature_2"}]},
		{"role":"model","parts":[{"text":"c","thoughtSignature":"invalid_sig_unknown_1"}]},
		{"role":"model","parts":[{"text":"d","thoughtSignature":"invalid_sig_unknown_2"}]}
	]}`)

	out := SanitizeGeminiRequestThoughtSignatures(input, "contents")

	for i := 0; i < 4; i++ {
		path := fmt.Sprintf("contents.%d.parts.0.thoughtSignature", i)
		if ojson.GetBytes(out, path).Exists() {
			t.Fatalf("expected part %d signature to be dropped, got: %s", i, string(out))
		}
	}

	entries := hook.AllEntries()
	if len(entries) != 2 {
		t.Fatalf("expected 2 provider aggregates, got %d", len(entries))
	}
	for i, provider := range []SignatureProvider{SignatureProviderSWE, SignatureProviderUnknown} {
		entry := entries[i]
		if entry.Level != log.DebugLevel || len(entry.Data) != 0 {
			t.Fatalf("expected plain-text provider aggregate: level=%v fields=%v", entry.Level, entry.Data)
		}
		for _, field := range []string{"sanitized 2 thoughtSignatures", "sig_type=" + string(provider), "path=contents"} {
			if !strings.Contains(entry.Message, field) {
				t.Fatalf("console message omits %q: %q", field, entry.Message)
			}
		}
	}
}

func TestSanitizeGeminiRequestThoughtSignaturesSiblingBypassLogsSingleAggregate(t *testing.T) {
	hook := newSignatureDebugHook(t)
	for _, prefix := range []string{"", "gemini#", "google#"} {
		t.Run(prefix, func(t *testing.T) {
			hook.Reset()
			input := []byte(`{"contents":[{"role":"model","parts":[` +
				`{"functionCall":{"name":"first","args":{}},"thoughtSignature":"` + GeminiSkipThoughtSignatureValidator + `"},` +
				`{"functionCall":{"name":"second","args":{}},"thoughtSignature":"` + prefix + GeminiSkipThoughtSignatureValidator + `"},` +
				`{"functionCall":{"name":"third","args":{}},"thoughtSignature":"` + prefix + GeminiSkipThoughtSignatureValidator + `"}]}]}`)

			out := SanitizeGeminiRequestThoughtSignatures(input, "contents")
			if ojson.GetBytes(out, "contents.0.parts.1.thoughtSignature").Exists() ||
				ojson.GetBytes(out, "contents.0.parts.2.thoughtSignature").Exists() {
				t.Fatalf("sibling bypass was not removed: %s", out)
			}
			entries := hook.AllEntries()
			if len(entries) != 1 || entries[0].Level != log.DebugLevel {
				t.Fatalf("expected one debug log entry, got %v", entries)
			}
			entry := entries[0]
			for _, field := range []string{
				"sanitized 2 thoughtSignatures",
				"action=drop",
				"part=function_call",
				"sig_type=bypass",
				`reason="sibling calls must be unsigned"`,
			} {
				if !strings.Contains(entry.Message, field) {
					t.Fatalf("console message omits %q: %q", field, entry.Message)
				}
			}
		})
	}
}

func TestSanitizeGeminiRequestThoughtSignaturesInvalidSiblingStillLogsAtDebug(t *testing.T) {
	hook := newSignatureDebugHook(t)
	input := []byte(`{"request":{"contents":[{"role":"model","parts":[` +
		`{"functionCall":{"name":"first","args":{}},"thoughtSignature":"` + GeminiSkipThoughtSignatureValidator + `"},` +
		`{"functionCall":{"name":"second","args":{}},"thoughtSignature":"invalid_sibling_signature"},` +
		`{"functionCall":{"name":"third","args":{}},"thoughtSignature":"` + GeminiSkipThoughtSignatureValidator + `"}]}]}}`)

	// Independent requests must not be suppressed by a process-wide deduplication cache.
	for range 2 {
		hook.Reset()
		out := SanitizeGeminiRequestThoughtSignatures(input, "request.contents")
		if ojson.GetBytes(out, "request.contents.0.parts.1.thoughtSignature").Exists() {
			t.Fatalf("invalid sibling signature was not removed: %s", out)
		}
		entries := hook.AllEntries()
		if len(entries) != 2 {
			t.Fatalf("expected 2 distinct provider groups at debug, got %v", entries)
		}
		foundInvalid := false
		foundBypass := false
		for _, entry := range entries {
			if entry.Level != log.DebugLevel {
				t.Fatalf("unexpected entry level: %v", entry.Level)
			}
			if strings.Contains(entry.Message, "sig_type=unknown") && strings.Contains(entry.Message, "sanitized 1 thoughtSignature") {
				foundInvalid = true
			}
			if strings.Contains(entry.Message, "sig_type=bypass") && strings.Contains(entry.Message, "sanitized 1 thoughtSignature") {
				foundBypass = true
			}
			if !strings.Contains(entry.Message, "path=request.contents") {
				t.Fatalf("console message omits path: %q", entry.Message)
			}
		}
		if !foundInvalid || !foundBypass {
			t.Fatalf("missing expected provider logs: invalid=%t bypass=%t in %v", foundInvalid, foundBypass, entries)
		}
		assertSignatureDebugDoesNotLeak(t, hook, "invalid_sibling_signature")
	}
}

func TestSanitizeGeminiRequestThoughtSignaturesForeignPrefixedBypassLogsAtDebug(t *testing.T) {
	hook := newSignatureDebugHook(t)
	for _, prefix := range []string{"claude#", "gpt#", "swe#"} {
		foreign := prefix + GeminiSkipThoughtSignatureValidator
		for _, siblings := range [][]string{{foreign}, {foreign, "invalid_sibling"}, {"invalid_sibling", foreign}} {
			hook.Reset()
			parts := `{"functionCall":{"name":"first","args":{}},"thoughtSignature":"` + GeminiSkipThoughtSignatureValidator + `"}`
			for _, sig := range siblings {
				parts += `,{"functionCall":{"name":"sibling","args":{}},"thoughtSignature":"` + sig + `"}`
			}
			input := []byte(`{"contents":[{"role":"model","parts":[` + parts + `]}]}`)
			out := SanitizeGeminiRequestThoughtSignatures(input, "contents")
			for i := range siblings {
				if ojson.GetBytes(out, fmt.Sprintf("contents.0.parts.%d.thoughtSignature", i+1)).Exists() {
					t.Fatalf("foreign sibling signature was not removed: %s", out)
				}
			}
			entries := hook.AllEntries()
			expectedCountWord := fmt.Sprintf("sanitized %d thoughtSignature", len(siblings))
			if len(siblings) > 1 {
				expectedCountWord = fmt.Sprintf("sanitized %d thoughtSignatures", len(siblings))
			}
			if len(entries) != 1 || entries[0].Level != log.DebugLevel ||
				!strings.Contains(entries[0].Message, expectedCountWord) {
				t.Fatalf("foreign prefix %q must stay visible at debug, got %v", prefix, entries)
			}
			assertSignatureDebugDoesNotLeak(t, hook, foreign)
		}
	}
}

func TestSanitizeGeminiRequestThoughtSignaturesReasonGroupsRemainDistinct(t *testing.T) {
	hook := newSignatureDebugHook(t)
	input := []byte(`{"contents":[` +
		`{"role":"user","parts":[{"functionResponse":{"name":"f","response":{}},"thoughtSignature":"invalid_response_sig"}]},` +
		`{"role":"model","parts":[{"text":"answer","thoughtSignature":"invalid_text_sig"}]}]}`)
	SanitizeGeminiRequestThoughtSignatures(input, "contents")

	entries := hook.AllEntries()
	if len(entries) != 2 || entries[0].Message == entries[1].Message {
		t.Fatalf("different reason groups must have distinct console messages, got %v", entries)
	}
	for i, reason := range []string{
		"tool responses cannot carry signatures",
		"text parts cannot carry signatures",
	} {
		if !strings.Contains(entries[i].Message, fmt.Sprintf("reason=%q", reason)) {
			t.Fatalf("console message omits reason: %q", entries[i].Message)
		}
	}
	assertSignatureDebugDoesNotLeak(t, hook, "invalid_response_sig")
	assertSignatureDebugDoesNotLeak(t, hook, "invalid_text_sig")
}

func TestSanitizeGeminiRequestThoughtSignaturesPreservesField2WrappedUUIDFunctionCall(t *testing.T) {
	sig := testGemini3ThoughtSignature([]byte("e24830a7-5cd6-42fe-998b-ee539e72b9c3"))
	input := []byte(`{"request":{"contents":[{"role":"model","parts":[{"functionCall":{"name":"f","args":{}},"thoughtSignature":"` + sig + `"}]}]}}`)

	out := SanitizeGeminiRequestThoughtSignatures(input, "request.contents")

	if got := ojson.GetBytes(out, "request.contents.0.parts.0.thoughtSignature").String(); got != sig {
		t.Fatalf("thoughtSignature = %q, want wrapped UUID signature preserved. Output: %s", got, string(out))
	}
}

func BenchmarkSanitizeGeminiRequestThoughtSignaturesNormalizedHistory(b *testing.B) {
	for _, turns := range []int{1, 16, 64} {
		b.Run(fmt.Sprintf("turns_%d", turns), func(b *testing.B) {
			input := normalizedGeminiSignatureHistory(turns, 8<<20)
			output := SanitizeGeminiRequestThoughtSignatures(input, "contents")
			if &output[0] != &input[0] {
				b.Fatal("normalized payload was copied")
			}
			b.ReportAllocs()
			b.SetBytes(int64(len(input)))
			b.ResetTimer()

			for b.Loop() {
				benchmarkSanitizeGeminiRequestOutput = SanitizeGeminiRequestThoughtSignatures(input, "contents")
			}
		})
	}
}

func normalizedGeminiSignatureHistory(turns, totalPayloadBytes int) []byte {
	payload := strings.Repeat("x", totalPayloadBytes/turns)
	var builder strings.Builder
	builder.Grow(totalPayloadBytes + turns*256)
	builder.WriteString(`{"contents":[`)
	for i := 0; i < turns; i++ {
		if i > 0 {
			builder.WriteByte(',')
		}
		builder.WriteString(`{"role":"model","parts":[{"functionCall":{"name":"lookup","args":{"value":"`)
		builder.WriteString(payload)
		builder.WriteString(`"}},"thoughtSignature":"`)
		builder.WriteString(GeminiSkipThoughtSignatureValidator)
		builder.WriteString(`"}]},{"role":"user","parts":[{"functionResponse":{"name":"lookup","response":{"result":"ok"}}}]}`)
	}
	builder.WriteString(`]}`)
	return []byte(builder.String())
}

func TestSanitizeGeminiRequestThoughtSignaturesRemovesFunctionResponseSignature(t *testing.T) {
	input := []byte(`{"contents":[{"role":"user","parts":[{"functionResponse":{"name":"f","response":{"result":"ok"},"thoughtSignature":"bad","thoughtSignature":"worse"},"thoughtSignature":"bad"}]}]}`)

	out := SanitizeGeminiRequestThoughtSignatures(input, "contents")

	if ojson.GetBytes(out, "contents.0.parts.0.thoughtSignature").Exists() {
		t.Fatalf("functionResponse top-level thoughtSignature should be removed. Output: %s", string(out))
	}
	if ojson.GetBytes(out, "contents.0.parts.0.functionResponse.thoughtSignature").Exists() {
		t.Fatalf("functionResponse nested thoughtSignature should be removed. Output: %s", string(out))
	}
}

func TestSanitizeGeminiRequestThoughtSignatures_PreservesToolCallAndResponseSignatures(t *testing.T) {
	const liveCapturedToolCallSig = "ErUDCrIDCAISrQMBEU0yD9ECvDhSY1DQJNUGafArdfd2mDfO8VQq7XjLx/91zESuo0QPSdkRFWkLeVIocSQmQULonYMOJcs6XDLV2LTRC9myb3MCCP9CUoWbEeqhAvXKTScyS3nwBDDVJYuDDbY3YvR4V86T/DnU3qufpaVZ3wQOiJVyBVZ515dYTN+XGq7SuUc3RpfAqVU06jgxaCM0WKV4Df5mGMJWb25e/aFG2Jc7upSqpf3n6aElj+4c/eWr4GdKd0TUIElXBZ0HEN/vNcWzD3F0S4MeVbk1LDakL6HG6oyaSS2gocxYNYxqm9mdMHaXYa4mIYqWqmqBEnbgcHp8H4fgqBxc3Cx8C3otV8IarO5OALaVDA3NaXB1zjLet1587kEpkCNr9OvrYOES2nCl/i4EgbPK01nlXo+Wwm5jsZU5nEG4/Z0bErzqC5TKwOsqpJ7afL2sPWI0IGrXhXL+QCumWCS5iUtwybSkL7CYSk9GC+iY+ev6FAmC4V5JEc4OaWOc9+m/29LniN/iPTSxtUQSZT94pUa3/irIIdH7ReAS3cpeM6OTvumR1PwNxXx3XM1mEGc="
	sigModel := testGemini3ThoughtSignature([]byte{0x01, 0x0c, 0x39})

	input := []byte(`{"contents":[{"role":"user","parts":[{"text":"hello"}]},{"role":"model","parts":[{"toolCall":{"toolType":"GOOGLE_SEARCH_WEB","id":"1"},"thoughtSignature":"` + liveCapturedToolCallSig + `"},{"toolResponse":{"toolType":"GOOGLE_SEARCH_WEB","id":"1"},"thoughtSignature":"` + liveCapturedToolCallSig + `"},{"functionCall":{"name":"f","args":{}},"thoughtSignature":"` + sigModel + `"}]}]}`)

	out := SanitizeGeminiRequestThoughtSignatures(input, "contents")

	if got := ojson.GetBytes(out, "contents.1.parts.0.thoughtSignature").String(); got != liveCapturedToolCallSig {
		t.Fatalf("toolCall thoughtSignature = %q, want %q. Output: %s", got, liveCapturedToolCallSig, string(out))
	}
	if got := ojson.GetBytes(out, "contents.1.parts.1.thoughtSignature").String(); got != liveCapturedToolCallSig {
		t.Fatalf("toolResponse thoughtSignature = %q, want %q. Output: %s", got, liveCapturedToolCallSig, string(out))
	}
	if got := ojson.GetBytes(out, "contents.1.parts.2.thoughtSignature").String(); got != sigModel {
		t.Fatalf("functionCall thoughtSignature = %q, want %q. Output: %s", got, sigModel, string(out))
	}
}

func TestSanitizeGeminiRequestThoughtSignatures_SkipsToolCallAndToolResponseParts(t *testing.T) {
	// Server-side tool blocks (toolCall and toolResponse) carry their own signatures/envelopes
	// that must be echoed back to the API untouched.
	const arbitrarySig = "arbitrary_opaque_tool_sig_value"
	input := []byte(`{"contents":[{"role":"model","parts":[
		{"toolCall":{"toolType":"GOOGLE_SEARCH_WEB","args":{}},"thoughtSignature":"` + arbitrarySig + `"},
		{"toolResponse":{"toolType":"GOOGLE_SEARCH_WEB","response":{}},"thoughtSignature":"` + arbitrarySig + `"}
	]}]}`)

	out := SanitizeGeminiRequestThoughtSignatures(input, "contents")

	if got := ojson.GetBytes(out, "contents.0.parts.0.thoughtSignature").String(); got != arbitrarySig {
		t.Fatalf("toolCall thoughtSignature = %q, want preserved %q", got, arbitrarySig)
	}
	if got := ojson.GetBytes(out, "contents.0.parts.1.thoughtSignature").String(); got != arbitrarySig {
		t.Fatalf("toolResponse thoughtSignature = %q, want preserved %q", got, arbitrarySig)
	}
}

func TestSanitizeGeminiRequestThoughtSignatures_SkipsSnakeCaseToolCallAndResponseParts(t *testing.T) {
	// Defensively ensure snake_case tool_call and tool_response variants are also skipped
	const arbitrarySig = "arbitrary_snake_tool_sig"
	input := []byte(`{"contents":[{"role":"model","parts":[
		{"tool_call":{"tool_type":"GOOGLE_SEARCH_WEB","args":{}},"thought_signature":"` + arbitrarySig + `"},
		{"tool_response":{"tool_type":"GOOGLE_SEARCH_WEB","response":{}},"thought_signature":"` + arbitrarySig + `"}
	]}]}`)

	out := SanitizeGeminiRequestThoughtSignatures(input, "contents")

	if got := ojson.GetBytes(out, "contents.0.parts.0.thought_signature").String(); got != arbitrarySig {
		t.Fatalf("tool_call thought_signature = %q, want preserved %q", got, arbitrarySig)
	}
	if got := ojson.GetBytes(out, "contents.0.parts.1.thought_signature").String(); got != arbitrarySig {
		t.Fatalf("tool_response thought_signature = %q, want preserved %q", got, arbitrarySig)
	}
}

func TestSanitizeGeminiRequestThoughtSignatures_DropsForeignSignatureOnTextPart(t *testing.T) {
	// An arbitrary unknown or foreign signature on a model text part must be dropped
	// to prevent upstream Gemini 400 "Corrupted thought signature" errors.
	const foreignSig = "claude_or_invalid_signature"
	input := []byte(`{"contents":[{"role":"model","parts":[{"text":"answer","thoughtSignature":"` + foreignSig + `"}]}]}`)

	out := SanitizeGeminiRequestThoughtSignatures(input, "contents")

	if ojson.GetBytes(out, "contents.0.parts.0.thoughtSignature").Exists() {
		t.Fatalf("expected foreign signature on text part to be dropped, got %s", string(out))
	}
}

func TestSanitizeGeminiRequestThoughtSignatures_MixedToolCallAndUnsignedFunctionCall(t *testing.T) {
	// In a mixed turn with toolCall and unsigned functionCall, the toolCall signature
	// must be preserved, and the first functionCall must receive the bypass sentinel.
	const toolSig = "ErUDCrIDCAISrQMBEU0yD9ECvDhSY1DQJNUGafArdfd2mDfO8VQq7XjLx/91zESuo0QPSdkRFWkLeVIocSQmQULonYMOJcs6XDLV2LTRC9myb3MCCP9CUoWbEeqhAvXKTScyS3nwBDDVJYuDDbY3YvR4V86T/DnU3qufpaVZ3wQOiJVyBVZ515dYTN+XGq7SuUc3RpfAqVU06jgxaCM0WKV4Df5mGMJWb25e/aFG2Jc7upSqpf3n6aElj+4c/eWr4GdKd0TUIElXBZ0HEN/vNcWzD3F0S4MeVbk1LDakL6HG6oyaSS2gocxYNYxqm9mdMHaXYa4mIYqWqmqBEnbgcHp8H4fgqBxc3Cx8C3otV8IarO5OALaVDA3NaXB1zjLet1587kEpkCNr9OvrYOES2nCl/i4EgbPK01nlXo+Wwm5jsZU5nEG4/Z0bErzqC5TKwOsqpJ7afL2sPWI0IGrXhXL+QCumWCS5iUtwybSkL7CYSk9GC+iY+ev6FAmC4V5JEc4OaWOc9+m/29LniN/iPTSxtUQSZT94pUa3/irIIdH7ReAS3cpeM6OTvumR1PwNxXx3XM1mEGc="
	input := []byte(`{"contents":[{"role":"model","parts":[
		{"toolCall":{"toolType":"GOOGLE_SEARCH_WEB","id":"1"},"thoughtSignature":"` + toolSig + `"},
		{"functionCall":{"name":"my_func","args":{}}}
	]}]}`)

	out := SanitizeGeminiRequestThoughtSignatures(input, "contents")

	if got := ojson.GetBytes(out, "contents.0.parts.0.thoughtSignature").String(); got != toolSig {
		t.Fatalf("toolCall signature = %q, want preserved %q", got, toolSig)
	}
	if got := ojson.GetBytes(out, "contents.0.parts.1.thoughtSignature").String(); got != GeminiSkipThoughtSignatureValidator {
		t.Fatalf("functionCall signature = %q, want bypass %q. Output: %s", got, GeminiSkipThoughtSignatureValidator, string(out))
	}
}

func bareTinkReplayPayload(sig string) []byte {
	return []byte(`{"contents":[` +
		`{"role":"user","parts":[{"text":"list"}]},` +
		`{"role":"model","parts":[` +
		`{"text":"thinking","thought":true},` +
		`{"functionCall":{"name":"list_dir","args":{"path":"."}},"thoughtSignature":"` + sig + `"}]},` +
		`{"role":"user","parts":[{"functionResponse":{"name":"list_dir","response":{"files":[]}}}]},` +
		`{"role":"model","parts":[{"text":"done","thoughtSignature":"` + sig + `"}]}]}`)
}

func TestSanitizeGeminiRequestThoughtSignatures_PreservesVertexBareTink(t *testing.T) {
	sig := testGeminiBareTinkSignature(405)
	out := SanitizeGeminiRequestThoughtSignatures(bareTinkReplayPayload(sig), "contents")

	if got := ojson.GetBytes(out, "contents.1.parts.1.thoughtSignature").String(); got != sig {
		t.Fatalf("functionCall signature = %q, want original bare-Tink value", got)
	}
	if got := ojson.GetBytes(out, "contents.3.parts.0.thoughtSignature").String(); got != sig {
		t.Fatalf("text signature = %q, want original bare-Tink value", got)
	}
}

func TestSanitizeNonVertexGeminiRequestThoughtSignatures_ReplacesVertexBareTink(t *testing.T) {
	sig := testGeminiBareTinkSignature(405)
	out := SanitizeNonVertexGeminiRequestThoughtSignatures(bareTinkReplayPayload(sig), "contents")

	if got := ojson.GetBytes(out, "contents.1.parts.1.thoughtSignature").String(); got != GeminiSkipThoughtSignatureValidator {
		t.Fatalf("functionCall signature = %q, want bypass sentinel", got)
	}
	if ojson.GetBytes(out, "contents.3.parts.0.thoughtSignature").Exists() {
		t.Fatalf("text signature should be dropped: %s", out)
	}
	if got := ojson.GetBytes(out, "contents.1.parts.0.thought").Bool(); !got {
		t.Fatalf("thought part must stay untouched: %s", out)
	}
}

func TestSanitizeNonVertexGeminiRequestThoughtSignatures_PreservesWrappedEnvelope(t *testing.T) {
	sig := testGeminiThoughtSignatureEnvelope()
	out := SanitizeNonVertexGeminiRequestThoughtSignatures(bareTinkReplayPayload(sig), "contents")

	if got := ojson.GetBytes(out, "contents.1.parts.1.thoughtSignature").String(); got != sig {
		t.Fatalf("functionCall signature = %q, want wrapped envelope preserved", got)
	}
	if got := ojson.GetBytes(out, "contents.3.parts.0.thoughtSignature").String(); got != sig {
		t.Fatalf("text signature = %q, want wrapped envelope preserved", got)
	}
}

func TestSanitizeGeminiRequestThoughtSignatures_StripsEmptySystemInstructionParts(t *testing.T) {
	t.Run("drops_systemInstruction_when_all_parts_are_empty_objects", func(t *testing.T) {
		input := []byte(`{"request":{"systemInstruction":{"parts":[{}]},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		out := SanitizeGeminiRequestThoughtSignatures(input, "request.contents")
		if ojson.GetBytes(out, "request.systemInstruction").Exists() {
			t.Fatalf("expected request.systemInstruction to be removed, got %s", out)
		}
	})

	t.Run("retains_non_empty_systemInstruction_parts", func(t *testing.T) {
		input := []byte(`{"systemInstruction":{"parts":[{},{"text":"keep rule"},{}]},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
		out := SanitizeGeminiRequestThoughtSignatures(input, "contents")
		parts := ojson.GetBytes(out, "systemInstruction.parts").Array()
		if len(parts) != 1 || parts[0].Get("text").String() != "keep rule" {
			t.Fatalf("unexpected systemInstruction.parts: %s", out)
		}
	})

	t.Run("reuses_payload_when_systemInstruction_parts_are_valid", func(t *testing.T) {
		input := []byte(`{"systemInstruction":{"parts":[{"text":"keep rule"}]},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
		out := SanitizeGeminiRequestThoughtSignatures(input, "contents")
		if &out[0] != &input[0] {
			t.Fatal("valid systemInstruction payload was unexpectedly copied")
		}
	})
}

func TestSanitizeNonVertexGeminiRequestThoughtSignaturesDoc_ReplacesVertexBareTink(t *testing.T) {
	sig := testGeminiBareTinkSignature(405)
	doc := ojson.NewDoc(bareTinkReplayPayload(sig))
	SanitizeNonVertexGeminiRequestThoughtSignaturesDoc(doc, "contents")

	if got := doc.Get("contents.1.parts.1.thoughtSignature").String(); got != GeminiSkipThoughtSignatureValidator {
		t.Fatalf("functionCall signature = %q, want bypass sentinel", got)
	}
	if doc.Get("contents.3.parts.0.thoughtSignature").Exists() {
		t.Fatalf("text signature should be dropped: %s", doc.String())
	}
}

func TestSanitizeVertexGeminiRequestThoughtSignatures_ReplacesWrappedAndPreservesBareTink(t *testing.T) {
	wrapped := testGeminiThoughtSignatureEnvelope()
	bare := testGeminiBareTinkSignature(405)

	t.Run("replaces_wrapped_on_first_functionCall_and_drops_on_siblings_and_non_calls", func(t *testing.T) {
		input := []byte(`{"contents":[` +
			`{"role":"user","parts":[{"text":"step 1"}]},` +
			`{"role":"model","parts":[` +
			`{"text":"thinking","thought":true,"thoughtSignature":"` + wrapped + `"},` +
			`{"functionCall":{"name":"list_dir","args":{"path":"."}},"thoughtSignature":"` + wrapped + `"},` +
			`{"functionCall":{"name":"list_dir","args":{"path":"src"}},"thoughtSignature":"` + wrapped + `"},` +
			`{"text":"done","thoughtSignature":"gemini#` + wrapped + `"}` +
			`]},` +
			`{"role":"user","parts":[{"functionResponse":{"name":"list_dir","response":{"files":[]}}}]},` +
			`{"role":"model","parts":[` +
			`{"function_call":{"name":"read_file","args":{"path":"a.go"}},"extra_content":{"google":{"thought_signature":"` + wrapped + `"}}}` +
			`]}]}`)

		out := SanitizeVertexGeminiRequestThoughtSignatures(input, "contents")
		if ojson.GetBytes(out, "contents.1.parts.0.thoughtSignature").Exists() {
			t.Fatalf("wrapped thought signature should be dropped: %s", out)
		}
		if !ojson.GetBytes(out, "contents.1.parts.0.thought").Bool() {
			t.Fatalf("thought part must stay untouched: %s", out)
		}
		if got := ojson.GetBytes(out, "contents.1.parts.1.thoughtSignature").String(); got != GeminiSkipThoughtSignatureValidator {
			t.Fatalf("first functionCall signature = %q, want bypass sentinel; out=%s", got, out)
		}
		if ojson.GetBytes(out, "contents.1.parts.2.thoughtSignature").Exists() {
			t.Fatalf("sibling functionCall wrapped signature should be dropped: %s", out)
		}
		if ojson.GetBytes(out, "contents.1.parts.3.thoughtSignature").Exists() {
			t.Fatalf("prefixed wrapped text signature should be dropped: %s", out)
		}
		if got := ojson.GetBytes(out, "contents.3.parts.0.thoughtSignature").String(); got != GeminiSkipThoughtSignatureValidator {
			t.Fatalf("snake_case function_call signature = %q, want bypass sentinel; out=%s", got, out)
		}
		if ojson.GetBytes(out, "contents.3.parts.0.extra_content").Exists() {
			t.Fatalf("empty extra_content shell should be pruned: %s", out)
		}

		// Idempotent fast-path: a sanitized payload must not be rewritten again.
		again := SanitizeVertexGeminiRequestThoughtSignatures(out, "contents")
		if &again[0] != &out[0] {
			t.Fatalf("sanitized payload was unexpectedly copied on second pass: %s", again)
		}
	})

	t.Run("preserves_vertex_bare_tink_and_server_side_tools", func(t *testing.T) {
		input := []byte(`{"contents":[` +
			`{"role":"user","parts":[{"text":"search"}]},` +
			`{"role":"model","parts":[` +
			`{"toolCall":{"id":"search_1","toolType":"GOOGLE_SEARCH_WEB"},"thoughtSignature":"` + wrapped + `"},` +
			`{"functionCall":{"name":"list_dir","args":{"path":"."}},"thoughtSignature":"` + bare + `"},` +
			`{"text":"summary","thoughtSignature":"` + bare + `"}` +
			`]}]}`)

		doc := ojson.NewDoc(input)
		SanitizeVertexGeminiRequestThoughtSignaturesDoc(doc, "contents")
		if got := doc.Get("contents.1.parts.0.thoughtSignature").String(); got != wrapped {
			t.Fatalf("server-side toolCall signature = %q, want untouched %q", got, wrapped)
		}
		if got := doc.Get("contents.1.parts.1.thoughtSignature").String(); got != bare {
			t.Fatalf("bare-Tink functionCall signature = %q, want preserved %q", got, bare)
		}
		if got := doc.Get("contents.1.parts.2.thoughtSignature").String(); got != bare {
			t.Fatalf("bare-Tink text signature = %q, want preserved %q", got, bare)
		}
	})
}

func TestSanitizeGeminiRequestThoughtSignaturesDoc_SnakeCaseFunctionCallAndResponse(t *testing.T) {
	input := []byte(`{"contents":[` +
		`{"role":"model","parts":[{"function_call":{"name":"get_weather"},"thoughtSignature":"` + GeminiSkipThoughtSignatureValidator + `"}]},` +
		`{"role":"user","parts":[{"function_response":{"name":"get_weather","response":{}},"thoughtSignature":"abc"}]}` +
		`]}`)
	doc := ojson.NewDoc(input)
	SanitizeGeminiRequestThoughtSignaturesDoc(doc, "contents")

	if got := doc.Get("contents.0.parts.0.thoughtSignature").String(); got != GeminiSkipThoughtSignatureValidator {
		t.Fatalf("snake_case function_call sentinel = %q, want %q; out=%s", got, GeminiSkipThoughtSignatureValidator, doc.String())
	}
	if doc.Get("contents.1.parts.0.thoughtSignature").Exists() {
		t.Fatalf("snake_case function_response thoughtSignature should be stripped; out=%s", doc.String())
	}
}

func TestSanitizeGeminiRequestThoughtSignatures_SnakeCaseFunctionCallBypassAndParallel(t *testing.T) {
	t.Run("unsigned_first_function_call_gets_bypass", func(t *testing.T) {
		input := []byte(`{"contents":[{"role":"model","parts":[{"function_call":{"name":"first","args":{}}},{"function_call":{"name":"second","args":{}}}]}]}`)
		out := SanitizeGeminiRequestThoughtSignatures(input, "contents")

		if got := ojson.GetBytes(out, "contents.0.parts.0.thoughtSignature").String(); got != GeminiSkipThoughtSignatureValidator {
			t.Fatalf("first snake_case function_call signature = %q, want bypass sentinel; out=%s", got, out)
		}
		if ojson.GetBytes(out, "contents.0.parts.1.thoughtSignature").Exists() {
			t.Fatalf("second parallel snake_case function_call should stay unsigned; out=%s", out)
		}
	})

	t.Run("parallel_bypass_stripped_on_sibling_only", func(t *testing.T) {
		input := []byte(`{"contents":[{"role":"model","parts":[` +
			`{"function_call":{"name":"first","args":{}},"thought_signature":"` + GeminiSkipThoughtSignatureValidator + `"},` +
			`{"function_call":{"name":"second","args":{}},"thought_signature":"` + GeminiSkipThoughtSignatureValidator + `"}` +
			`]}]}`)
		out := SanitizeGeminiRequestThoughtSignatures(input, "contents")

		if got := ojson.GetBytes(out, "contents.0.parts.0.thoughtSignature").String(); got != GeminiSkipThoughtSignatureValidator {
			t.Fatalf("first snake_case function_call signature = %q, want bypass sentinel; out=%s", got, out)
		}
		if ojson.GetBytes(out, "contents.0.parts.0.thought_signature").Exists() {
			t.Fatalf("first snake_case function_call should normalize thought_signature to thoughtSignature; out=%s", out)
		}
		if ojson.GetBytes(out, "contents.0.parts.1.thoughtSignature").Exists() || ojson.GetBytes(out, "contents.0.parts.1.thought_signature").Exists() {
			t.Fatalf("sibling snake_case function_call bypass should be stripped; out=%s", out)
		}
	})

	t.Run("mixed_snake_and_camel_parallel_calls", func(t *testing.T) {
		nativeSig := testGemini3ThoughtSignature([]byte{0x01, 0x0c, 0x39})
		input := []byte(`{"contents":[{"role":"model","parts":[` +
			`{"function_call":{"name":"first","args":{}},"thoughtSignature":"` + nativeSig + `"},` +
			`{"functionCall":{"name":"second","args":{}}}` +
			`]}]}`)
		out := SanitizeGeminiRequestThoughtSignatures(input, "contents")

		if got := ojson.GetBytes(out, "contents.0.parts.0.thoughtSignature").String(); got != nativeSig {
			t.Fatalf("first snake_case function_call signature = %q, want %q; out=%s", got, nativeSig, out)
		}
		if ojson.GetBytes(out, "contents.0.parts.1.thoughtSignature").Exists() {
			t.Fatalf("camelCase sibling after snake_case function_call should stay unsigned; out=%s", out)
		}
	})
}

func TestSanitizeGeminiRequestThoughtSignatures_SnakeCaseNestedSignatures(t *testing.T) {
	t.Run("replaces_nested_function_call_signature", func(t *testing.T) {
		sig := testGeminiThoughtSignature([]byte("e24830a7-5cd6-42fe-998b-ee539e72b9c3"))
		input := []byte(`{"contents":[{"role":"model","parts":[{"function_call":{"name":"f","args":{},"thought_signature":"` + sig + `","thoughtSignature":"` + sig + `"}}]}]}`)
		out := SanitizeGeminiRequestThoughtSignatures(input, "contents")

		if got := ojson.GetBytes(out, "contents.0.parts.0.thoughtSignature").String(); got != GeminiSkipThoughtSignatureValidator {
			t.Fatalf("thoughtSignature = %q, want bypass sentinel; out=%s", got, out)
		}
		if ojson.GetBytes(out, "contents.0.parts.0.function_call.thought_signature").Exists() ||
			ojson.GetBytes(out, "contents.0.parts.0.function_call.thoughtSignature").Exists() {
			t.Fatalf("nested function_call signature fields should be removed; out=%s", out)
		}
	})

	t.Run("strips_top_level_and_nested_function_response_signatures", func(t *testing.T) {
		input := []byte(`{"contents":[{"role":"user","parts":[{"function_response":{"name":"f","response":{"result":"ok"},"thoughtSignature":"bad1","thought_signature":"bad2"},"thought_signature":"bad3"}]}]}`)
		out := SanitizeGeminiRequestThoughtSignatures(input, "contents")

		for _, path := range []string{
			"contents.0.parts.0.thoughtSignature",
			"contents.0.parts.0.thought_signature",
			"contents.0.parts.0.function_response.thoughtSignature",
			"contents.0.parts.0.function_response.thought_signature",
		} {
			if ojson.GetBytes(out, path).Exists() {
				t.Fatalf("expected %s to be stripped; out=%s", path, out)
			}
		}
	})

	t.Run("reuses_unsigned_snake_case_function_response_payload", func(t *testing.T) {
		input := []byte(`{"contents":[{"role":"user","parts":[{"function_response":{"name":"f","response":{"result":"ok"}}}]}]}`)
		out := SanitizeGeminiRequestThoughtSignatures(input, "contents")

		if &out[0] != &input[0] {
			t.Fatal("unsigned snake_case function_response payload was copied")
		}
	})
}

func TestSanitizeGeminiRequestThoughtSignaturesDoc_EmptyThoughtSignaturePromotesFallback(t *testing.T) {
	sig := testGemini3ThoughtSignature([]byte{0x01, 0x0c, 0x39})

	tests := []struct {
		name           string
		partJSON       string
		fallbackRemove string
	}{
		{
			name:           "empty_string_with_extra_content_fallback",
			partJSON:       `{"functionCall":{"name":"get_weather","args":{}},"thoughtSignature":"","extra_content":{"google":{"thought_signature":"` + sig + `"}}}`,
			fallbackRemove: "contents.0.parts.0.extra_content.google.thought_signature",
		},
		{
			name:           "whitespace_with_extra_content_fallback",
			partJSON:       `{"functionCall":{"name":"get_weather","args":{}},"thoughtSignature":"   ","extra_content":{"google":{"thought_signature":"` + sig + `"}}}`,
			fallbackRemove: "contents.0.parts.0.extra_content.google.thought_signature",
		},
		{
			name:           "null_with_extra_content_fallback",
			partJSON:       `{"functionCall":{"name":"get_weather","args":{}},"thoughtSignature":null,"extra_content":{"google":{"thought_signature":"` + sig + `"}}}`,
			fallbackRemove: "contents.0.parts.0.extra_content.google.thought_signature",
		},
		{
			name:           "empty_string_with_snake_case_thought_signature_fallback",
			partJSON:       `{"functionCall":{"name":"get_weather","args":{}},"thoughtSignature":"","thought_signature":"` + sig + `"}`,
			fallbackRemove: "contents.0.parts.0.thought_signature",
		},
		{
			name:           "empty_string_with_nested_functionCall_fallback",
			partJSON:       `{"functionCall":{"name":"get_weather","args":{},"thoughtSignature":"` + sig + `"},"thoughtSignature":""}`,
			fallbackRemove: "contents.0.parts.0.functionCall.thoughtSignature",
		},
		{
			name:           "empty_string_on_text_part_with_extra_content_fallback",
			partJSON:       `{"text":"previous answer","thoughtSignature":"","extra_content":{"google":{"thought_signature":"` + sig + `"}}}`,
			fallbackRemove: "contents.0.parts.0.extra_content.google.thought_signature",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			doc := ojson.NewDoc([]byte(`{"contents":[{"role":"model","parts":[` + tt.partJSON + `]}]}`))
			SanitizeGeminiRequestThoughtSignaturesDoc(doc, "contents")

			if got := doc.Get("contents.0.parts.0.thoughtSignature").String(); got != sig {
				t.Fatalf("thoughtSignature = %q, want %q; out=%s", got, sig, doc.String())
			}
			if doc.Get(tt.fallbackRemove).Exists() {
				t.Fatalf("expected fallback field %s to be removed; out=%s", tt.fallbackRemove, doc.String())
			}
		})
	}
}

func TestSanitizeGeminiRequestThoughtSignatures_AllEmptySignaturePaths(t *testing.T) {
	t.Run("first_function_call_gets_bypass_and_clears_empty_fallback", func(t *testing.T) {
		input := []byte(`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"f","args":{}},"thoughtSignature":"","extra_content":{"google":{"thought_signature":"   "}}}]}]}`)
		out := SanitizeGeminiRequestThoughtSignatures(input, "contents")

		if got := ojson.GetBytes(out, "contents.0.parts.0.thoughtSignature").String(); got != GeminiSkipThoughtSignatureValidator {
			t.Fatalf("thoughtSignature = %q, want bypass sentinel; out=%s", got, out)
		}
		if ojson.GetBytes(out, "contents.0.parts.0.extra_content.google.thought_signature").Exists() {
			t.Fatalf("empty fallback field should be removed; out=%s", out)
		}
	})

	t.Run("text_part_strips_all_empty_signature_fields", func(t *testing.T) {
		input := []byte(`{"contents":[{"role":"model","parts":[{"text":"answer","thoughtSignature":"","thought_signature":null}]}]}`)
		out := SanitizeGeminiRequestThoughtSignatures(input, "contents")

		if ojson.GetBytes(out, "contents.0.parts.0.thoughtSignature").Exists() ||
			ojson.GetBytes(out, "contents.0.parts.0.thought_signature").Exists() {
			t.Fatalf("empty signature fields on text part should be stripped; out=%s", out)
		}
	})

	t.Run("function_response_strips_all_empty_signature_fields", func(t *testing.T) {
		input := []byte(`{"contents":[{"role":"user","parts":[{"functionResponse":{"name":"f","response":{"result":"ok"}},"thoughtSignature":"","extra_content":{"google":{"thought_signature":""}}}]}]}`)
		out := SanitizeGeminiRequestThoughtSignatures(input, "contents")

		if ojson.GetBytes(out, "contents.0.parts.0.thoughtSignature").Exists() ||
			ojson.GetBytes(out, "contents.0.parts.0.extra_content.google.thought_signature").Exists() {
			t.Fatalf("empty signature fields on functionResponse should be stripped; out=%s", out)
		}
	})
}

func TestSanitizeGeminiRequestThoughtSignatures_PrunesEmptyExtraContentShell(t *testing.T) {
	sig := testGemini3ThoughtSignature([]byte{0x01, 0x0c, 0x39})

	t.Run("function_call_prunes_empty_extra_content_shell", func(t *testing.T) {
		input := []byte(`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"get_weather","args":{}},"extra_content":{"google":{"thought_signature":"` + sig + `"}}}]}]}`)
		out := SanitizeGeminiRequestThoughtSignatures(input, "contents")
		part := ojson.GetBytesNoCopy(out, "contents.0.parts.0")
		if got := part.Get("thoughtSignature").String(); got != sig {
			t.Fatalf("thoughtSignature = %q, want %q; part=%s", got, sig, part.Raw)
		}
		if part.Get("extra_content").Exists() {
			t.Fatalf("empty extra_content shell should be pruned; part=%s", part.Raw)
		}
	})

	t.Run("function_response_prunes_empty_extra_content_shell", func(t *testing.T) {
		input := []byte(`{"contents":[{"role":"user","parts":[{"functionResponse":{"name":"f","response":{"result":"ok"}},"extra_content":{"google":{"thought_signature":"` + sig + `"}}}]}]}`)
		out := SanitizeGeminiRequestThoughtSignatures(input, "contents")
		part := ojson.GetBytesNoCopy(out, "contents.0.parts.0")
		if part.Get("extra_content").Exists() {
			t.Fatalf("empty extra_content shell on functionResponse should be pruned; part=%s", part.Raw)
		}
	})

	t.Run("preserves_non_empty_sibling_fields", func(t *testing.T) {
		input := []byte(`{"contents":[{"role":"model","parts":[{"text":"a","extra_content":{"google":{"thought_signature":"` + sig + `","keep":"yes"}}},{"text":"b","extra_content":{"google":{"thought_signature":"` + sig + `"},"keep":"yes"}}]}]}`)
		out := SanitizeGeminiRequestThoughtSignatures(input, "contents")

		p0 := ojson.GetBytesNoCopy(out, "contents.0.parts.0")
		if p0.Get("extra_content.google.thought_signature").Exists() || p0.Get("extra_content.google.keep").String() != "yes" {
			t.Fatalf("p0 should strip signature but preserve non-empty extra_content.google sibling: %s", p0.Raw)
		}
		p1 := ojson.GetBytesNoCopy(out, "contents.0.parts.1")
		if p1.Get("extra_content.google").Exists() || p1.Get("extra_content.keep").String() != "yes" {
			t.Fatalf("p1 should prune empty google but preserve extra_content sibling: %s", p1.Raw)
		}
	})

	t.Run("duplicate_google_and_extra_content_wrappers_pruned_and_siblings_preserved", func(t *testing.T) {
		input := []byte(`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"get_weather","args":{}},"extra_content":{"google":{"thought_signature":"` + sig + `"},"google":{}}},{"text":"two-google-sigs","extra_content":{"google":{"thought_signature":"` + sig + `"},"google":{"thought_signature":"` + sig + `"}}},{"text":"google-keep-and-sig","extra_content":{"google":{"keep":"yes"},"google":{"thought_signature":"` + sig + `"}}},{"text":"two-extra-sigs","extra_content":{"google":{"thought_signature":"` + sig + `"}},"extra_content":{"google":{"thought_signature":"` + sig + `"}}},{"text":"extra-keep-and-sig","extra_content":{"google":{"thought_signature":"` + sig + `"},"keep":"yes"},"extra_content":{"google":{"thought_signature":"` + sig + `"}}}]}]}`)
		out := SanitizeGeminiRequestThoughtSignatures(input, "contents")

		p0 := ojson.GetBytesNoCopy(out, "contents.0.parts.0")
		if p0.Get("thoughtSignature").String() != sig || p0.Get("extra_content").Exists() || strings.Contains(p0.Raw, "thought_signature") {
			t.Fatalf("p0 should normalize signature and prune duplicate empty google wrapper: %s", p0.Raw)
		}
		for _, idx := range []int{1, 3} {
			p := ojson.GetBytesNoCopy(out, fmt.Sprintf("contents.0.parts.%d", idx))
			if p.Get("thoughtSignature").String() != sig || p.Get("extra_content").Exists() || strings.Contains(p.Raw, "thought_signature") {
				t.Fatalf("p%d left extra_content or thought_signature: %s", idx, p.Raw)
			}
		}
		p2 := ojson.GetBytesNoCopy(out, "contents.0.parts.2")
		if p2.Get("thoughtSignature").String() != sig || strings.Contains(p2.Raw, "thought_signature") || p2.Get("extra_content.google.keep").String() != "yes" || strings.Count(p2.Raw, `"google"`) != 1 {
			t.Fatalf("p2 should strip duplicate google sig and keep non-empty google sibling: %s", p2.Raw)
		}
		p4 := ojson.GetBytesNoCopy(out, "contents.0.parts.4")
		if p4.Get("thoughtSignature").String() != sig || strings.Contains(p4.Raw, "thought_signature") || strings.Contains(p4.Raw, `"google"`) || p4.Get("extra_content.keep").String() != "yes" || strings.Count(p4.Raw, `"extra_content"`) != 1 {
			t.Fatalf("p4 should prune empty duplicate extra_content and keep sibling: %s", p4.Raw)
		}
	})
}

func TestSanitizeGeminiRequestThoughtSignatures_IgnoresNullToolFields(t *testing.T) {
	sig := testGemini3ThoughtSignature([]byte{0x01, 0x0c, 0x39})

	t.Run("null_function_call_on_leading_text_and_thought_does_not_corrupt_real_function_call", func(t *testing.T) {
		input := []byte(`{"contents":[{"role":"model","parts":[{"text":"plan","thought":true,"functionCall":null},{"text":"checking","functionCall":null},{"functionCall":{"name":"get_weather","args":{}},"thoughtSignature":"skip_thought_signature_validator"}]}]}`)
		out := SanitizeGeminiRequestThoughtSignatures(input, "contents")

		if ojson.GetBytes(out, "contents.0.parts.0.thoughtSignature").Exists() {
			t.Fatalf("thought part with null functionCall must not receive thoughtSignature; out=%s", out)
		}
		if ojson.GetBytes(out, "contents.0.parts.1.thoughtSignature").Exists() {
			t.Fatalf("text part with null functionCall must not receive thoughtSignature; out=%s", out)
		}
		if got := ojson.GetBytes(out, "contents.0.parts.2.thoughtSignature").String(); got != GeminiSkipThoughtSignatureValidator {
			t.Fatalf("real first functionCall thoughtSignature = %q, want %q; out=%s", got, GeminiSkipThoughtSignatureValidator, out)
		}
	})

	t.Run("null_function_call_before_unsigned_real_function_call_injects_bypass_on_real_call", func(t *testing.T) {
		input := []byte(`{"contents":[{"role":"model","parts":[{"text":"plan","thought":true,"function_call":null},{"functionCall":{"name":"get_weather","args":{}}}]}]}`)
		out := SanitizeGeminiRequestThoughtSignatures(input, "contents")

		if ojson.GetBytes(out, "contents.0.parts.0.thoughtSignature").Exists() {
			t.Fatalf("thought part with null function_call must not receive thoughtSignature; out=%s", out)
		}
		if got := ojson.GetBytes(out, "contents.0.parts.1.thoughtSignature").String(); got != GeminiSkipThoughtSignatureValidator {
			t.Fatalf("unsigned real first functionCall thoughtSignature = %q, want %q; out=%s", got, GeminiSkipThoughtSignatureValidator, out)
		}
	})

	t.Run("null_function_response_does_not_strip_signature_on_real_function_call", func(t *testing.T) {
		input := []byte(`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"get_weather","args":{}},"functionResponse":null,"thoughtSignature":"` + sig + `"}]},{"role":"model","parts":[{"function_call":{"name":"get_time","args":{}},"function_response":null,"thoughtSignature":"` + sig + `"}]}]}`)
		out := SanitizeGeminiRequestThoughtSignatures(input, "contents")

		if got := ojson.GetBytes(out, "contents.0.parts.0.thoughtSignature").String(); got != sig {
			t.Fatalf("camelCase functionCall with null functionResponse thoughtSignature = %q, want %q; out=%s", got, sig, out)
		}
		if got := ojson.GetBytes(out, "contents.1.parts.0.thoughtSignature").String(); got != sig {
			t.Fatalf("snake_case function_call with null function_response thoughtSignature = %q, want %q; out=%s", got, sig, out)
		}
	})

	t.Run("null_camel_case_falls_through_to_object_snake_case", func(t *testing.T) {
		input := []byte(`{"contents":[{"role":"model","parts":[{"functionCall":null,"function_call":{"name":"get_weather","args":{}}}]},{"role":"user","parts":[{"functionResponse":null,"function_response":{"name":"get_weather","response":{"ok":true}},"thoughtSignature":"` + sig + `"}]}]}`)
		out := SanitizeGeminiRequestThoughtSignatures(input, "contents")

		if got := ojson.GetBytes(out, "contents.0.parts.0.thoughtSignature").String(); got != GeminiSkipThoughtSignatureValidator {
			t.Fatalf("snake_case function_call alongside null functionCall thoughtSignature = %q, want %q; out=%s", got, GeminiSkipThoughtSignatureValidator, out)
		}
		if ojson.GetBytes(out, "contents.1.parts.0.thoughtSignature").Exists() {
			t.Fatalf("snake_case function_response alongside null functionResponse must strip thoughtSignature; out=%s", out)
		}
	})
}

func TestStripExtraContentGoogleThoughtSignature_HandlesCamelCaseExtraContent(t *testing.T) {
	partRaw := `{"text":"hello","extraContent":{"google":{"thoughtSignature":"sig-camel"}}}`
	if sig, exists := ExtraContentGoogleThoughtSignature(ojson.Parse(partRaw)); !exists || sig != "sig-camel" {
		t.Fatalf("ExtraContentGoogleThoughtSignature() = (%q, %v), want (sig-camel, true)", sig, exists)
	}

	partDoc := ojson.NewDocString(partRaw)
	strippedPart, changedPart := StripExtraContentGoogleThoughtSignaturePartDoc(partDoc)
	if !changedPart {
		t.Fatal("StripExtraContentGoogleThoughtSignaturePartDoc() changed = false, want true")
	}
	if strippedPart.Get("extraContent").Exists() || strings.Contains(strippedPart.String(), "thoughtSignature") {
		t.Fatalf("expected camelCase extraContent wrapper to be pruned: %s", strippedPart.String())
	}

	withSibling := ojson.NewDocString(`{"parts":[{"text":"hello","extraContent":{"google":{"thoughtSignature":"sig-camel","keep":"yes"}}}]}`)
	if !StripExtraContentGoogleThoughtSignatureDoc(withSibling, "parts.0") {
		t.Fatal("StripExtraContentGoogleThoughtSignatureDoc() = false, want true")
	}
	p0 := withSibling.Get("parts.0")
	if p0.Get("extraContent.google.thoughtSignature").Exists() || p0.Get("extraContent.google.keep").String() != "yes" {
		t.Fatalf("expected thoughtSignature stripped and sibling preserved: %s", p0.Raw)
	}
}

func TestSanitizeGeminiRequestThoughtSignatures_CaseInsensitiveModelRole(t *testing.T) {
	sig := testGemini3ThoughtSignature([]byte{0x01, 0x0c, 0x39})

	t.Run("uppercase_and_mixed_case_model_roles_are_sanitized", func(t *testing.T) {
		input := []byte(`{"contents":[` +
			`{"role":"MODEL","parts":[{"functionCall":{"name":"get_weather","args":{}}}]},` +
			`{"role":"Model","parts":[{"text":"answer","thoughtSignature":"invalid_sig"}]},` +
			`{"role":" model ","parts":[{"functionCall":{"name":"a","args":{}},"thoughtSignature":"` + GeminiSkipThoughtSignatureValidator + `"},{"functionCall":{"name":"b","args":{}},"thoughtSignature":"` + GeminiSkipThoughtSignatureValidator + `"}]}` +
			`]}`)

		out := SanitizeGeminiRequestThoughtSignatures(input, "contents")

		if got := ojson.GetBytes(out, "contents.0.parts.0.thoughtSignature").String(); got != GeminiSkipThoughtSignatureValidator {
			t.Fatalf("uppercase MODEL first functionCall thoughtSignature = %q, want %q; out=%s", got, GeminiSkipThoughtSignatureValidator, out)
		}
		if ojson.GetBytes(out, "contents.1.parts.0.thoughtSignature").Exists() {
			t.Fatalf("mixed-case Model text thoughtSignature should be dropped; out=%s", out)
		}
		if got := ojson.GetBytes(out, "contents.2.parts.0.thoughtSignature").String(); got != GeminiSkipThoughtSignatureValidator {
			t.Fatalf("trimmed model first functionCall thoughtSignature = %q, want %q; out=%s", got, GeminiSkipThoughtSignatureValidator, out)
		}
		if ojson.GetBytes(out, "contents.2.parts.1.thoughtSignature").Exists() {
			t.Fatalf("trimmed model sibling functionCall bypass should be dropped; out=%s", out)
		}
	})

	t.Run("normalized_uppercase_model_role_reuses_payload", func(t *testing.T) {
		input := []byte(`{"contents":[{"role":"MODEL","parts":[{"functionCall":{"name":"f","args":{}},"thoughtSignature":"` + sig + `"}]}]}`)
		out := SanitizeGeminiRequestThoughtSignatures(input, "contents")

		if got := ojson.GetBytes(out, "contents.0.parts.0.thoughtSignature").String(); got != sig {
			t.Fatalf("thoughtSignature = %q, want %q; out=%s", got, sig, out)
		}
		if &out[0] != &input[0] {
			t.Fatal("normalized uppercase MODEL payload was copied")
		}
	})
}

func TestSanitizeGeminiRequestThoughtSignatures_IgnoresNullServerSideToolFields(t *testing.T) {
	for _, field := range []string{"toolCall", "tool_call", "toolResponse", "tool_response"} {
		t.Run(field+"_null_does_not_skip_function_call_bypass", func(t *testing.T) {
			input := []byte(`{"contents":[{"role":"model","parts":[{"` + field + `":null,"functionCall":{"name":"get_weather","args":{}}}]}]}`)
			out := SanitizeGeminiRequestThoughtSignatures(input, "contents")

			if got := ojson.GetBytes(out, "contents.0.parts.0.thoughtSignature").String(); got != GeminiSkipThoughtSignatureValidator {
				t.Fatalf("null %s skipped bypass injection: got %q, want %q; out=%s", field, got, GeminiSkipThoughtSignatureValidator, out)
			}
		})

		t.Run(field+"_null_does_not_skip_invalid_text_signature_drop", func(t *testing.T) {
			input := []byte(`{"contents":[{"role":"model","parts":[{"` + field + `":null,"text":"hello","thoughtSignature":"invalid_foreign_sig"}]}]}`)
			out := SanitizeGeminiRequestThoughtSignatures(input, "contents")

			if ojson.GetBytes(out, "contents.0.parts.0.thoughtSignature").Exists() {
				t.Fatalf("null %s skipped invalid signature drop; out=%s", field, out)
			}
		})
	}

	t.Run("non_object_toolCall_does_not_skip_sanitization", func(t *testing.T) {
		input := []byte(`{"contents":[{"role":"model","parts":[{"toolCall":"not-an-object","functionCall":{"name":"get_weather","args":{}}}]}]}`)
		out := SanitizeGeminiRequestThoughtSignatures(input, "contents")

		if got := ojson.GetBytes(out, "contents.0.parts.0.thoughtSignature").String(); got != GeminiSkipThoughtSignatureValidator {
			t.Fatalf("non-object toolCall skipped bypass injection: got %q, want %q; out=%s", got, GeminiSkipThoughtSignatureValidator, out)
		}
	})
}

func TestSanitizeGeminiRequestThoughtSignaturesDocContextCarriesRequestID(t *testing.T) {
	hook := newSignatureDebugHook(t)
	const reqID = "019b9281-sig-0001"
	ctx := util.WithRequestID(context.Background(), reqID)

	doc := ojson.NewDocString(`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"a","args":{}},"thoughtSignature":"skip_thought_signature_validator"},{"functionCall":{"name":"b","args":{}},"thoughtSignature":"skip_thought_signature_validator"}]}]}`)
	SanitizeGeminiRequestThoughtSignaturesDocContext(ctx, doc, "contents")

	entries := hook.AllEntries()
	if len(entries) == 0 {
		t.Fatal("expected sanitized debug log entry")
	}
	for _, entry := range entries {
		if got := entry.Data["request_id"]; got != reqID {
			t.Fatalf("request_id = %v, want %q (msg=%q)", got, reqID, entry.Message)
		}
	}
}
