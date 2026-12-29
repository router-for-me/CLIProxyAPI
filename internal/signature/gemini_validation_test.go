package signature

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"

	"google.golang.org/protobuf/encoding/protowire"
)

func testGeminiThoughtSignature(payload []byte) string {
	return base64.StdEncoding.EncodeToString(payload)
}

func testGemini25ThoughtSignature(records ...[]byte) string {
	var payload []byte
	for _, record := range records {
		payload = protowire.AppendTag(payload, 1, protowire.BytesType)
		payload = protowire.AppendBytes(payload, record)
	}
	return testGeminiThoughtSignature(payload)
}

func testGemini3ThoughtSignature(payload []byte) string {
	var inner []byte
	inner = protowire.AppendTag(inner, 1, protowire.BytesType)
	inner = protowire.AppendBytes(inner, payload)

	var outer []byte
	outer = protowire.AppendTag(outer, 2, protowire.BytesType)
	outer = protowire.AppendBytes(outer, inner)
	return testGeminiThoughtSignature(outer)
}

func TestInspectGeminiThoughtSignature_AcceptsOpaqueBase64(t *testing.T) {
	sig := testGeminiThoughtSignature([]byte{0x12, 0x34, 0x56})

	info, err := InspectGeminiThoughtSignature(sig)
	if err != nil {
		t.Fatalf("InspectGeminiThoughtSignature failed: %v", err)
	}
	if info.IsBypassSentinel {
		t.Fatal("real signature should not be marked as bypass sentinel")
	}
	if info.DecodedLen != 3 {
		t.Fatalf("DecodedLen = %d, want 3", info.DecodedLen)
	}
	if info.FirstByte != 0x12 {
		t.Fatalf("FirstByte = 0x%02x, want 0x12", info.FirstByte)
	}
	if !info.HasObservedMarker {
		t.Fatal("HasObservedMarker should be true")
	}
	if info.Envelope != GeminiThoughtSignatureEnvelopeUnknown {
		t.Fatalf("Envelope = %q, want %q", info.Envelope, GeminiThoughtSignatureEnvelopeUnknown)
	}
	if info.KnownEnvelope {
		t.Fatal("KnownEnvelope should be false for incomplete opaque payload")
	}
}

func TestInspectGeminiThoughtSignature_AcceptsGemini31ProField2Envelope(t *testing.T) {
	// Shape observed in CPA-API/signatures/gemini/gemini-3.1-pro.txt.
	sig := testGemini3ThoughtSignature([]byte{0x01, 0x0c, 0x39, 0xd6, 0xc7, 0x34})

	info, err := InspectGeminiThoughtSignature(sig, GeminiThoughtSignatureValidationOptions{RequireKnownEnvelope: true})
	if err != nil {
		t.Fatalf("Gemini 3.1 Pro field-2 envelope should be known: %v", err)
	}
	if info.Envelope != GeminiThoughtSignatureEnvelopeProtobufField2 {
		t.Fatalf("Envelope = %q, want %q", info.Envelope, GeminiThoughtSignatureEnvelopeProtobufField2)
	}
	if !info.HasObservedMarker {
		t.Fatal("Gemini 3.1 Pro envelope should be marked as 0x12")
	}
	if info.RecordCount != 1 {
		t.Fatalf("RecordCount = %d, want 1", info.RecordCount)
	}
	if info.OpaquePayloadLen != 6 {
		t.Fatalf("OpaquePayloadLen = %d, want 6", info.OpaquePayloadLen)
	}
}

func TestInspectGeminiThoughtSignature_AcceptsCapturedGemini31FlashLiteEnvelope(t *testing.T) {
	// Captured in CPA-API/signatures/gemini/gemini-3.1-flash-lite.txt.
	const sig = "EjQKMgEMOdbHO0Gd+c9Mxk4ELwPGbpCEcp2mFfYYLix2UVtBH3fL8GECc4+JITVnHF4qZDsA"

	info, err := InspectGeminiThoughtSignature(sig, GeminiThoughtSignatureValidationOptions{RequireKnownEnvelope: true})
	if err != nil {
		t.Fatalf("captured Gemini 3.1 Flash Lite envelope should be known: %v", err)
	}
	if info.Envelope != GeminiThoughtSignatureEnvelopeProtobufField2 {
		t.Fatalf("Envelope = %q, want %q", info.Envelope, GeminiThoughtSignatureEnvelopeProtobufField2)
	}
	if info.RecordCount != 1 {
		t.Fatalf("RecordCount = %d, want 1", info.RecordCount)
	}
	if info.OpaquePayloadLen != 50 {
		t.Fatalf("OpaquePayloadLen = %d, want 50", info.OpaquePayloadLen)
	}
}

func TestInspectGeminiThoughtSignature_AcceptsServerSideToolProtobufEnvelope(t *testing.T) {
	// Real live capture from Gemini 3.8 Flash toolCall (googleSearch)
	const liveCapturedToolCallSig = "ErUDCrIDCAISrQMBEU0yD9ECvDhSY1DQJNUGafArdfd2mDfO8VQq7XjLx/91zESuo0QPSdkRFWkLeVIocSQmQULonYMOJcs6XDLV2LTRC9myb3MCCP9CUoWbEeqhAvXKTScyS3nwBDDVJYuDDbY3YvR4V86T/DnU3qufpaVZ3wQOiJVyBVZ515dYTN+XGq7SuUc3RpfAqVU06jgxaCM0WKV4Df5mGMJWb25e/aFG2Jc7upSqpf3n6aElj+4c/eWr4GdKd0TUIElXBZ0HEN/vNcWzD3F0S4MeVbk1LDakL6HG6oyaSS2gocxYNYxqm9mdMHaXYa4mIYqWqmqBEnbgcHp8H4fgqBxc3Cx8C3otV8IarO5OALaVDA3NaXB1zjLet1587kEpkCNr9OvrYOES2nCl/i4EgbPK01nlXo+Wwm5jsZU5nEG4/Z0bErzqC5TKwOsqpJ7afL2sPWI0IGrXhXL+QCumWCS5iUtwybSkL7CYSk9GC+iY+ev6FAmC4V5JEc4OaWOc9+m/29LniN/iPTSxtUQSZT94pUa3/irIIdH7ReAS3cpeM6OTvumR1PwNxXx3XM1mEGc="

	info, err := InspectGeminiThoughtSignature(liveCapturedToolCallSig, GeminiThoughtSignatureValidationOptions{RequireKnownEnvelope: true})
	if err != nil {
		t.Fatalf("captured Gemini 3.8 Flash server-side toolCall envelope should be known: %v", err)
	}
	if info.Envelope != GeminiThoughtSignatureEnvelopeProtobufField2 {
		t.Fatalf("Envelope = %q, want %q", info.Envelope, GeminiThoughtSignatureEnvelopeProtobufField2)
	}
	if !info.KnownEnvelope {
		t.Fatal("KnownEnvelope should be true for server-side toolCall envelope")
	}
	if provider := DetectSignatureProviderForBlock(liveCapturedToolCallSig, SignatureBlockKindGeminiModelPart); provider != SignatureProviderGemini {
		t.Fatalf("DetectSignatureProviderForBlock = %q, want %q", provider, SignatureProviderGemini)
	}
}

func TestInspectGeminiThoughtSignature_RejectsMalformedToolInvocationPayload(t *testing.T) {
	// 1. Truncated protobuf
	truncated := testGemini3ThoughtSignature([]byte{0x08, 0x02, 0x12, 0x10, 0x01}) // declares 16 bytes, only gives 1
	if info, err := InspectGeminiThoughtSignature(truncated, GeminiThoughtSignatureValidationOptions{RequireKnownEnvelope: true}); err == nil && info.KnownEnvelope {
		t.Fatal("truncated inner protobuf payload should not be a known envelope")
	}

	// 2. Valid protobuf without Tink 0x01 prefix in any bytes field
	noTink := testGemini3ThoughtSignature([]byte{0x08, 0x02, 0x12, 0x04, 0x99, 0x98, 0x97, 0x96})
	if info, err := InspectGeminiThoughtSignature(noTink, GeminiThoughtSignatureValidationOptions{RequireKnownEnvelope: true}); err == nil && info.KnownEnvelope {
		t.Fatal("protobuf payload without Tink 0x01 prefix should not be a known envelope")
	}

	// 3. Protobuf with pure varint, no bytes field
	pureVarint := testGemini3ThoughtSignature([]byte{0x08, 0x02, 0x10, 0x05})
	if info, err := InspectGeminiThoughtSignature(pureVarint, GeminiThoughtSignatureValidationOptions{RequireKnownEnvelope: true}); err == nil && info.KnownEnvelope {
		t.Fatal("protobuf payload without length-delimited bytes field should not be a known envelope")
	}
}

func TestValidateGeminiFunctionCallPairing_AcceptsServerSideToolBlocks(t *testing.T) {
	input := []byte(`{
		"contents": [
			{
				"role": "model",
				"parts": [
					{"toolCall": {"id": "search_1", "toolType": "GOOGLE_SEARCH_WEB"}},
					{"toolResponse": {"id": "search_1", "response": {}}},
					{"functionCall": {"id": "call_1", "name": "do_something", "args": {}}}
				]
			},
			{
				"role": "user",
				"parts": [
					{"functionResponse": {"id": "call_1", "name": "do_something", "response": {"result": "ok"}}}
				]
			}
		]
	}`)
	if err := ValidateGeminiFunctionCallPairing(input); err != nil {
		t.Fatalf("pairing validator should accept server-side tool blocks alongside functionCall: %v", err)
	}
}

func TestInspectGeminiThoughtSignature_AcceptsGemini3WrappedUUIDEnvelope(t *testing.T) {
	const providerUUID = "e24830a7-5cd6-42fe-998b-ee539e72b9c3"
	sig := testGemini3ThoughtSignature([]byte(providerUUID))

	info, err := InspectGeminiThoughtSignature(sig, GeminiThoughtSignatureValidationOptions{RequireKnownEnvelope: true})
	if err != nil {
		t.Fatalf("Gemini 3 wrapped UUID envelope should be known: %v", err)
	}
	if info.Envelope != GeminiThoughtSignatureEnvelopeProtobufField2 {
		t.Fatalf("Envelope = %q, want %q", info.Envelope, GeminiThoughtSignatureEnvelopeProtobufField2)
	}
	if info.RecordCount != 1 {
		t.Fatalf("RecordCount = %d, want 1", info.RecordCount)
	}
	if info.OpaquePayloadLen != len(providerUUID) {
		t.Fatalf("OpaquePayloadLen = %d, want %d", info.OpaquePayloadLen, len(providerUUID))
	}
	if provider := DetectSignatureProviderForBlock(sig, SignatureBlockKindGeminiFunctionCall); provider != SignatureProviderGemini {
		t.Fatalf("provider = %q, want %q", provider, SignatureProviderGemini)
	}
}

// TestInspectGeminiThoughtSignature_RejectsGemini25Field1Envelope pins the removal
// of the repeated field-1 envelope. Gemini 2.5 is out of scope, so its signatures
// are no longer a known envelope; they degrade to the bypass sentinel on Gemini
// model parts instead of being replayed verbatim.
func TestInspectGeminiThoughtSignature_RejectsGemini25Field1Envelope(t *testing.T) {
	sig := testGemini25ThoughtSignature([]byte{0x01, 0x8f}, []byte{0x01, 0x90, 0x91})

	if _, err := InspectGeminiThoughtSignature(sig, GeminiThoughtSignatureValidationOptions{RequireKnownEnvelope: true}); err == nil {
		t.Fatal("Gemini 2.5 field-1 envelope should no longer be a known envelope")
	}

	info, err := InspectGeminiThoughtSignature(sig)
	if err != nil {
		t.Fatalf("inspection without RequireKnownEnvelope should still succeed: %v", err)
	}
	if info.Envelope != GeminiThoughtSignatureEnvelopeUnknown {
		t.Fatalf("Envelope = %q, want %q", info.Envelope, GeminiThoughtSignatureEnvelopeUnknown)
	}
	if info.KnownEnvelope {
		t.Fatal("KnownEnvelope should be false for the retired field-1 envelope")
	}

	// Gemini model parts still recover through the documented sentinel.
	decision := DecideSignatureCompatibility(SignatureProviderGemini, sig, SignatureBlockKindGeminiModelPart)
	if decision.Action != SignatureActionReplaceWithGeminiBypass {
		t.Fatalf("action = %q, want %q", decision.Action, SignatureActionReplaceWithGeminiBypass)
	}
	if decision.ReplacementSignature != GeminiSkipThoughtSignatureValidator {
		t.Fatalf("replacement = %q, want %q", decision.ReplacementSignature, GeminiSkipThoughtSignatureValidator)
	}
}

func TestInspectGeminiThoughtSignature_RejectsMalformedKnownEnvelope(t *testing.T) {
	// Field 2 with a nested field 1 is not enough. Observed Gemini 3 payloads
	// wrap an opaque blob that starts with internal version byte 0x01.
	sig := testGemini3ThoughtSignature([]byte{0x02, 0x0c, 0x39})

	if IsValidGeminiThoughtSignature(sig, GeminiThoughtSignatureValidationOptions{RequireKnownEnvelope: true}) {
		t.Fatal("malformed Gemini 3 envelope should fail known-envelope validation")
	}
}

func TestInspectGeminiThoughtSignature_ClassifiesASCIIUUIDAsOpaque(t *testing.T) {
	sig := testGeminiThoughtSignature([]byte("e24830a7-5cd6-42fe-998b-ee539e72b9c3"))

	info, err := InspectGeminiThoughtSignature(sig)
	if err != nil {
		t.Fatalf("opaque base64 UUID should pass default validation: %v", err)
	}
	if info.Envelope != GeminiThoughtSignatureEnvelopeASCIIUUID {
		t.Fatalf("Envelope = %q, want %q", info.Envelope, GeminiThoughtSignatureEnvelopeASCIIUUID)
	}
	if info.KnownEnvelope {
		t.Fatal("base64 UUID should not be a known protobuf envelope")
	}
	if IsValidGeminiThoughtSignature(sig, GeminiThoughtSignatureValidationOptions{RequireKnownEnvelope: true}) {
		t.Fatal("base64 UUID should fail when known envelope is required")
	}
}

func TestInspectGeminiThoughtSignature_ObservedMarkerOption(t *testing.T) {
	sig := testGeminiThoughtSignature([]byte{0x45, 0x12})

	if _, err := InspectGeminiThoughtSignature(sig); err != nil {
		t.Fatalf("default validation should accept opaque base64 payload: %v", err)
	}
	_, err := InspectGeminiThoughtSignature(sig, GeminiThoughtSignatureValidationOptions{RequireObservedMarker: true})
	if err == nil {
		t.Fatal("RequireObservedMarker should reject payloads without 0x12 marker")
	}
	if !strings.Contains(err.Error(), "expected observed marker") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestInspectGeminiThoughtSignature_BypassSentinelRequiresOption(t *testing.T) {
	if IsValidGeminiThoughtSignature(GeminiSkipThoughtSignatureValidator) {
		t.Fatal("bypass sentinel should not be valid by default")
	}

	info, err := InspectGeminiThoughtSignature(GeminiSkipThoughtSignatureValidator, GeminiThoughtSignatureValidationOptions{AllowBypassSentinel: true})
	if err != nil {
		t.Fatalf("bypass sentinel should be accepted when explicitly allowed: %v", err)
	}
	if !info.IsBypassSentinel {
		t.Fatal("sentinel should be marked as bypass")
	}
	if info.BypassSentinel != GeminiSkipThoughtSignatureValidator {
		t.Fatalf("BypassSentinel = %q, want %q", info.BypassSentinel, GeminiSkipThoughtSignatureValidator)
	}
}

func TestInspectGeminiThoughtSignature_RejectsInvalidBase64(t *testing.T) {
	if IsValidGeminiThoughtSignature("not valid base64!!!") {
		t.Fatal("invalid base64 should be rejected")
	}
}

func TestValidateGeminiThoughtSignatures_FirstFunctionCallRequiresSignature(t *testing.T) {
	input := []byte(`{
		"contents": [{
			"role": "model",
			"parts": [
				{"functionCall": {"id": "call-1", "name": "read_file", "args": {}}}
			]
		}]
	}`)

	err := ValidateGeminiThoughtSignatures(input)
	if err == nil {
		t.Fatal("missing first functionCall thoughtSignature should fail")
	}
	if !strings.Contains(err.Error(), "missing thoughtSignature on first functionCall") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestValidateGeminiThoughtSignatures_AllowsUnsignedParallelSibling(t *testing.T) {
	input := []byte(`{
		"contents": [{
			"role": "model",
			"parts": [
				{
					"functionCall": {"id": "call-1", "name": "read_file", "args": {}},
					"thoughtSignature": "skip_thought_signature_validator"
				},
				{"functionCall": {"id": "call-2", "name": "read_file", "args": {}}}
			]
		}]
	}`)

	if err := ValidateGeminiThoughtSignatures(input, GeminiThoughtSignatureValidationOptions{AllowBypassSentinel: true}); err != nil {
		t.Fatalf("unsigned parallel sibling should be valid: %v", err)
	}
}

func TestValidateGeminiThoughtSignatures_RejectsSentinelOutsideFirstFunctionCall(t *testing.T) {
	tests := []struct {
		name  string
		parts string
	}{
		{
			name: "parallel sibling",
			parts: `[
				{"functionCall":{"name":"first","args":{}},"thoughtSignature":"skip_thought_signature_validator"},
				{"functionCall":{"name":"second","args":{}},"thoughtSignature":"skip_thought_signature_validator"}
			]`,
		},
		{
			name:  "thought part",
			parts: `[{"text":"hidden","thought":true,"thoughtSignature":"skip_thought_signature_validator"}]`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := []byte(`{"contents":[{"role":"model","parts":` + tt.parts + `}]}`)
			err := ValidateGeminiThoughtSignatures(input, GeminiThoughtSignatureValidationOptions{AllowBypassSentinel: true})
			if err == nil || !strings.Contains(err.Error(), "allowed only on the first model functionCall") {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestValidateGeminiThoughtSignatures_CallAfterTextStartsNewGroup(t *testing.T) {
	t.Run("rejects_unsigned_call_after_text", func(t *testing.T) {
		input := []byte(`{
			"contents": [{
				"role": "model",
				"parts": [
					{"functionCall": {"id": "call-1", "name": "read_file", "args": {}}, "thoughtSignature": "skip_thought_signature_validator"},
					{"text": "more"},
					{"functionCall": {"id": "call-2", "name": "read_file", "args": {}}}
				]
			}]
		}`)
		err := ValidateGeminiThoughtSignatures(input, GeminiThoughtSignatureValidationOptions{AllowBypassSentinel: true})
		if err == nil || !strings.Contains(err.Error(), "missing thoughtSignature on first functionCall") {
			t.Fatalf("expected missing thoughtSignature error on call after text, got %v", err)
		}
	})

	t.Run("accepts_sentinel_on_call_after_text", func(t *testing.T) {
		input := []byte(`{
			"contents": [{
				"role": "model",
				"parts": [
					{"functionCall": {"id": "call-1", "name": "read_file", "args": {}}, "thoughtSignature": "skip_thought_signature_validator"},
					{"text": "more"},
					{"functionCall": {"id": "call-2", "name": "read_file", "args": {}}, "thoughtSignature": "skip_thought_signature_validator"}
				]
			}]
		}`)
		if err := ValidateGeminiThoughtSignatures(input, GeminiThoughtSignatureValidationOptions{AllowBypassSentinel: true}); err != nil {
			t.Fatalf("expected sentinel on call after text to be valid, got %v", err)
		}
	})
}

func TestValidateGeminiThoughtSignatures_RejectsNonCanonicalNestedSignature(t *testing.T) {
	signature := testGemini3ThoughtSignature([]byte{0x01, 0x0c, 0x39})
	input := []byte(`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"first","args":{},"thoughtSignature":"` + signature + `"}}]}]}`)

	err := ValidateGeminiThoughtSignatures(input)
	if err == nil || !strings.Contains(err.Error(), "canonical top-level field") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestValidateGeminiThoughtSignatures_AcceptsWrappedRequestAndSentinelWhenAllowed(t *testing.T) {
	input := []byte(`{
		"request": {
			"contents": [{
				"role": "model",
				"parts": [
					{
						"functionCall": {"id": "call-1", "name": "read_file", "args": {}},
						"thoughtSignature": "skip_thought_signature_validator"
					}
				]
			}]
		}
	}`)

	err := ValidateGeminiThoughtSignatures(input, GeminiThoughtSignatureValidationOptions{AllowBypassSentinel: true})
	if err != nil {
		t.Fatalf("sentinel should be valid when explicitly allowed: %v", err)
	}
}

func TestValidateGeminiThoughtSignatures_RejectsInvalidTextPartSignature(t *testing.T) {
	input := []byte(`{
		"contents": [{
				"role": "model",
				"parts": [
				{"text": "previous answer", "thoughtSignature": "bad!!!"}
			]
		}]
	}`)

	err := ValidateGeminiThoughtSignatures(input)
	if err == nil {
		t.Fatal("invalid text-part thoughtSignature should fail")
	}
	if !strings.Contains(err.Error(), "base64 decode failed") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestValidateGeminiThoughtSignatures_IgnoresNullToolFields(t *testing.T) {
	sig := testGemini3ThoughtSignature([]byte{0x01, 0x0c, 0x39})

	t.Run("accepts_real_first_function_call_after_null_function_call_thought", func(t *testing.T) {
		input := []byte(`{
			"contents": [{
				"role": "model",
				"parts": [
					{"text": "thinking", "thought": true, "functionCall": null},
					{"functionCall": {"id": "call-1", "name": "read_file", "args": {}}, "thoughtSignature": "skip_thought_signature_validator"}
				]
			}]
		}`)
		if err := ValidateGeminiThoughtSignatures(input, GeminiThoughtSignatureValidationOptions{AllowBypassSentinel: true}); err != nil {
			t.Fatalf("expected valid payload with null functionCall on leading thought, got %v", err)
		}
	})

	t.Run("accepts_signed_function_call_with_null_function_response", func(t *testing.T) {
		input := []byte(`{
			"contents": [{
				"role": "model",
				"parts": [
					{"functionCall": {"id": "call-1", "name": "read_file", "args": {}}, "functionResponse": null, "thoughtSignature": "` + sig + `"}
				]
			}]
		}`)
		if err := ValidateGeminiThoughtSignatures(input); err != nil {
			t.Fatalf("expected valid signed functionCall with null functionResponse, got %v", err)
		}
	})
}

func TestValidateGeminiFunctionCallPairing_IgnoresNullToolFields(t *testing.T) {
	t.Run("accepts_leading_null_function_call_and_paired_response", func(t *testing.T) {
		input := []byte(`{
			"contents": [
				{
					"role": "model",
					"parts": [
						{"text": "thinking", "thought": true, "functionCall": null, "functionResponse": null},
						{"functionCall": {"id": "call-1", "name": "read_file", "args": {}}, "functionResponse": null}
					]
				},
				{
					"role": "user",
					"parts": [
						{"functionCall": null, "functionResponse": {"id": "call-1", "name": "read_file", "response": {"ok": true}}}
					]
				}
			]
		}`)
		if err := ValidateGeminiFunctionCallPairing(input); err != nil {
			t.Fatalf("expected valid pairing with null tool fields, got %v", err)
		}
	})

	t.Run("null_camel_case_falls_through_to_snake_case_object", func(t *testing.T) {
		input := []byte(`{
			"contents": [
				{
					"role": "model",
					"parts": [
						{"functionCall": null, "function_call": {"id": "call-1", "name": "read_file", "args": {}}}
					]
				},
				{
					"role": "user",
					"parts": [
						{"functionResponse": null, "function_response": {"id": "call-1", "name": "read_file", "response": {"ok": true}}}
					]
				}
			]
		}`)
		if err := ValidateGeminiFunctionCallPairing(input); err != nil {
			t.Fatalf("expected valid pairing falling through null camelCase to snake_case, got %v", err)
		}
	})
}

func TestValidateGeminiThoughtSignatures_NonArrayTopLevelContentsFallsThroughToRequestContents(t *testing.T) {
	for _, tc := range []struct {
		name       string
		topValue   string
		wantErrSub string
	}{
		{
			name:       "null_top_level_contents_does_not_shadow_request_contents",
			topValue:   "null",
			wantErrSub: "request.contents[0].parts[0]: missing thoughtSignature on first functionCall",
		},
		{
			name:       "object_top_level_contents_does_not_shadow_request_contents",
			topValue:   "{}",
			wantErrSub: "request.contents[0].parts[0]: missing thoughtSignature on first functionCall",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := []byte(`{
				"contents": ` + tc.topValue + `,
				"request": {
					"contents": [{
						"role": "model",
						"parts": [
							{"functionCall": {"id": "call-1", "name": "read_file", "args": {}}}
						]
					}]
				}
			}`)
			err := ValidateGeminiThoughtSignatures(input)
			if err == nil {
				t.Fatalf("expected validation error on request.contents when top-level contents is %s, got nil", tc.topValue)
			}
			if !strings.Contains(err.Error(), tc.wantErrSub) {
				t.Fatalf("ValidateGeminiThoughtSignatures() err = %v, want substring %q", err, tc.wantErrSub)
			}
		})
	}

	t.Run("null_top_level_contents_accepts_valid_request_contents", func(t *testing.T) {
		input := []byte(`{
			"contents": null,
			"request": {
				"contents": [{
					"role": "model",
					"parts": [
						{"functionCall": {"id": "call-1", "name": "read_file", "args": {}}, "thoughtSignature": "skip_thought_signature_validator"}
					]
				}]
			}
		}`)
		if err := ValidateGeminiThoughtSignatures(input, GeminiThoughtSignatureValidationOptions{AllowBypassSentinel: true}); err != nil {
			t.Fatalf("expected valid request.contents with top-level contents=null, got %v", err)
		}
	})

	t.Run("top_level_array_contents_takes_precedence_over_request_contents", func(t *testing.T) {
		input := []byte(`{
			"contents": [{
				"role": "model",
				"parts": [
					{"functionCall": {"id": "call-1", "name": "read_file", "args": {}}}
				]
			}],
			"request": {
				"contents": [{
					"role": "model",
					"parts": [
						{"functionCall": {"id": "call-1", "name": "read_file", "args": {}}, "thoughtSignature": "skip_thought_signature_validator"}
					]
				}]
			}
		}`)
		err := ValidateGeminiThoughtSignatures(input, GeminiThoughtSignatureValidationOptions{AllowBypassSentinel: true})
		if err == nil {
			t.Fatal("expected error from top-level contents array")
		}
		if !strings.Contains(err.Error(), "contents[0].parts[0]: missing thoughtSignature on first functionCall") || strings.Contains(err.Error(), "request.contents") {
			t.Fatalf("expected top-level contents path in error, got %v", err)
		}
	})
}

func TestValidateGeminiFunctionCallPairing_NonArrayTopLevelContentsFallsThroughToRequestContents(t *testing.T) {
	for _, tc := range []struct {
		name       string
		topValue   string
		wantErrSub string
	}{
		{
			name:       "null_top_level_contents_does_not_shadow_request_contents",
			topValue:   "null",
			wantErrSub: "request.contents[0].parts[0]: missing functionCall.name",
		},
		{
			name:       "object_top_level_contents_does_not_shadow_request_contents",
			topValue:   "{}",
			wantErrSub: "request.contents[0].parts[0]: missing functionCall.name",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := []byte(`{
				"contents": ` + tc.topValue + `,
				"request": {
					"contents": [{
						"role": "model",
						"parts": [
							{"functionCall": {"id": "call-1", "args": {}}}
						]
					}]
				}
			}`)
			err := ValidateGeminiFunctionCallPairing(input)
			if err == nil {
				t.Fatalf("expected pairing validation error on request.contents when top-level contents is %s, got nil", tc.topValue)
			}
			if !strings.Contains(err.Error(), tc.wantErrSub) {
				t.Fatalf("ValidateGeminiFunctionCallPairing() err = %v, want substring %q", err, tc.wantErrSub)
			}
		})
	}

	t.Run("null_top_level_contents_without_request_contents_returns_nil", func(t *testing.T) {
		input := []byte(`{"contents": null}`)
		if err := ValidateGeminiFunctionCallPairing(input); err != nil {
			t.Fatalf("expected nil when no array contents exists, got %v", err)
		}
	})
}

func TestValidateGeminiFunctionCallPairing_ValidParallelGroup(t *testing.T) {
	input := []byte(`{
		"contents": [
			{
				"role": "model",
				"parts": [
					{"functionCall": {"id": "call-1", "name": "weather", "args": {"city": "Paris"}}},
					{"functionCall": {"id": "call-2", "name": "weather", "args": {"city": "London"}}}
				]
			},
			{
				"role": "user",
				"parts": [
					{"functionResponse": {"id": "call-1", "name": "weather", "response": {"temp": "15C"}}},
					{"functionResponse": {"id": "call-2", "name": "weather", "response": {"temp": "12C"}}}
				]
			}
		]
	}`)

	if err := ValidateGeminiFunctionCallPairing(input); err != nil {
		t.Fatalf("valid pairing failed: %v", err)
	}
}

func TestValidateGeminiFunctionCallPairing_AllowsUserBoundaryBeforeResponse(t *testing.T) {
	payload := []byte(`{"contents":[{"role":"model","parts":[{"functionCall":{"id":"call-1","name":"run","args":{}}}]},{"role":"user","parts":[{"text":"boundary"}]},{"role":"user","parts":[{"functionResponse":{"id":"call-1","name":"run","response":{"result":"ok"}}}]}]}`)
	if err := ValidateGeminiFunctionCallPairing(payload); err != nil {
		t.Fatalf("user boundary before function response should be accepted: %v", err)
	}
}

func TestValidateGeminiFunctionCallPairing_RejectsModelBoundaryBeforeResponse(t *testing.T) {
	payload := []byte(`{"contents":[{"role":"model","parts":[{"functionCall":{"id":"call-1","name":"run","args":{}}}]},{"role":"model","parts":[{"text":"boundary"}]},{"role":"user","parts":[{"functionResponse":{"id":"call-1","name":"run","response":{"result":"ok"}}}]}]}`)
	if err := ValidateGeminiFunctionCallPairing(payload); err == nil {
		t.Fatal("model boundary before function response should be rejected")
	}
}

func TestValidateGeminiFunctionCallPairing_RejectsEmptyContentBoundaryBeforeResponse(t *testing.T) {
	for _, boundary := range []string{
		`{"role":"user","parts":[]}`,
		`{"role":"user"}`,
		`{"role":"user","parts":null}`,
	} {
		payload := []byte(`{"contents":[{"role":"model","parts":[{"functionCall":{"id":"call-1","name":"run","args":{}}}]},` + boundary + `,{"role":"model","parts":[{"functionResponse":{"id":"call-1","name":"run","response":{"result":"ok"}}}]}]}`)
		if err := ValidateGeminiFunctionCallPairing(payload); err == nil {
			t.Fatalf("content boundary %s before function response was accepted", boundary)
		}
	}
}

func TestValidateGeminiFunctionCallPairing_RejectsResponseCountMismatch(t *testing.T) {
	input := []byte(`{
		"contents": [
			{
				"role": "model",
				"parts": [
					{"functionCall": {"id": "call-1", "name": "weather", "args": {}}},
					{"functionCall": {"id": "call-2", "name": "weather", "args": {}}}
				]
			},
			{
				"role": "user",
				"parts": [
					{"functionResponse": {"id": "call-1", "name": "weather", "response": {}}}
				]
			}
		]
	}`)

	err := ValidateGeminiFunctionCallPairing(input)
	if err == nil {
		t.Fatal("response count mismatch should fail")
	}
	if !strings.Contains(err.Error(), "does not match pending functionCall count") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestValidateGeminiFunctionCallPairing_RejectsMissingFunctionCallName(t *testing.T) {
	input := []byte(`{
		"contents": [{
			"role": "model",
			"parts": [
				{"functionCall": {"id": "call-1", "args": {}}}
			]
		}]
	}`)

	err := ValidateGeminiFunctionCallPairing(input)
	if err == nil {
		t.Fatal("missing functionCall name should fail")
	}
	if !strings.Contains(err.Error(), "missing functionCall.name") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestValidateGeminiFunctionCallPairing_RejectsIDMismatch(t *testing.T) {
	input := []byte(`{
		"contents": [
			{
				"role": "model",
				"parts": [
					{"functionCall": {"id": "call-1", "name": "weather", "args": {}}}
				]
			},
			{
				"role": "user",
				"parts": [
					{"functionResponse": {"id": "call-other", "name": "weather", "response": {}}}
				]
			}
		]
	}`)

	err := ValidateGeminiFunctionCallPairing(input)
	if err == nil {
		t.Fatal("id mismatch should fail")
	}
	if !strings.Contains(err.Error(), "does not match functionCall.id") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestValidateGeminiFunctionCallPairing_RejectsMissingResponseName(t *testing.T) {
	input := []byte(`{
		"contents": [
			{
				"role": "model",
				"parts": [
					{"functionCall": {"id": "call-1", "name": "weather", "args": {}}}
				]
			},
			{
				"role": "user",
				"parts": [
					{"functionResponse": {"id": "call-1", "response": {}}}
				]
			}
		]
	}`)

	err := ValidateGeminiFunctionCallPairing(input)
	if err == nil {
		t.Fatal("missing response name should fail")
	}
	if !strings.Contains(err.Error(), "missing functionResponse.name") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestValidateGeminiFunctionCallPairing_RejectsSameContentInterleaving(t *testing.T) {
	input := []byte(`{
		"contents": [{
			"role": "model",
			"parts": [
				{"functionCall": {"id": "call-1", "name": "weather", "args": {}}},
				{"functionResponse": {"id": "call-1", "name": "weather", "response": {}}}
			]
		}]
	}`)

	err := ValidateGeminiFunctionCallPairing(input)
	if err == nil {
		t.Fatal("same-content interleaving should fail")
	}
	if !strings.Contains(err.Error(), "must not be interleaved") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestIsValidGeminiThoughtSignature_AgyNativeSamples(t *testing.T) {
	samplesPath, ok := agyGeminiThoughtSignatureSamplesPath()
	if !ok {
		t.Skip("agy gemini corpus missing; run docs/native-prompt-capture/scripts/harvest_agy_gemini_signatures.py")
	}
	raw, err := os.ReadFile(samplesPath)
	if err != nil {
		t.Fatalf("read samples: %v", err)
	}
	var samples []string
	if err := json.Unmarshal(raw, &samples); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(samples) < 10 {
		t.Fatalf("expected >=10 agy gemini thoughtSignature samples, got %d", len(samples))
	}
	opts := GeminiThoughtSignatureValidationOptions{RequireKnownEnvelope: false} // agy native mix includes envelopes CPA may still transport-reject separately
	for i, sig := range samples {
		if !IsValidGeminiThoughtSignature(sig, opts) {
			t.Fatalf("sample %d invalid (len=%d prefix=%q)", i, len(sig), sig[:12])
		}
	}
}

func agyGeminiThoughtSignatureSamplesPath() (string, bool) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return "", false
	}
	repo := filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
	path := filepath.Join(repo, "docs", "native-prompt-capture", "corpus", "agy-gemini-thought-signatures", "samples.json")
	if _, err := os.Stat(path); err != nil {
		return path, false
	}
	return path, true
}

// testGeminiBareTinkSignature builds a synthetic Vertex-style bare-Tink
// signature: one TINK prefix byte, a four-byte big-endian key id, then filler
// ciphertext up to total length n. The shape mirrors the 2026-10-26 Vertex
// captures without embedding any real provider payload.
func testGeminiBareTinkSignature(n int) string {
	if n < geminiBareTinkMinLen {
		n = geminiBareTinkMinLen
	}
	payload := []byte{0x01, 0x8f, 0x3d, 0x6b, 0x5f}
	for len(payload) < n {
		payload = append(payload, byte(0xA0+len(payload)%0x20))
	}
	return testGeminiThoughtSignature(payload)
}

func TestInspectGeminiThoughtSignature_AcceptsVertexBareTinkEnvelope(t *testing.T) {
	sig := testGeminiBareTinkSignature(606)

	info, err := InspectGeminiThoughtSignature(sig, GeminiThoughtSignatureValidationOptions{RequireKnownEnvelope: true})
	if err != nil {
		t.Fatalf("Vertex bare-Tink envelope should be a known envelope: %v", err)
	}
	if info.Envelope != GeminiThoughtSignatureEnvelopeBareTink {
		t.Fatalf("Envelope = %q, want %q", info.Envelope, GeminiThoughtSignatureEnvelopeBareTink)
	}
	if !info.KnownEnvelope {
		t.Fatal("KnownEnvelope should be true for the bare-Tink envelope")
	}
	if info.FirstByte != 0x01 {
		t.Fatalf("FirstByte = %#02x, want 0x01", info.FirstByte)
	}
	if info.RecordCount != 1 {
		t.Fatalf("RecordCount = %d, want 1", info.RecordCount)
	}
	if info.OpaquePayloadLen != 606 {
		t.Fatalf("OpaquePayloadLen = %d, want 606", info.OpaquePayloadLen)
	}
	if info.HasObservedMarker {
		t.Fatal("bare-Tink payload starts with 0x01, not the 0x12 observed marker")
	}

	if provider := DetectSignatureProviderForBlock(sig, SignatureBlockKindGeminiModelPart); provider != SignatureProviderGemini {
		t.Fatalf("DetectSignatureProviderForBlock(model part) = %q, want %q", provider, SignatureProviderGemini)
	}
	if provider := DetectSignatureProviderForBlock(sig, SignatureBlockKindGeminiFunctionCall); provider != SignatureProviderGemini {
		t.Fatalf("DetectSignatureProviderForBlock(functionCall) = %q, want %q", provider, SignatureProviderGemini)
	}

	decision := DecideSignatureCompatibility(SignatureProviderGemini, sig, SignatureBlockKindGeminiFunctionCall)
	if decision.Action != SignatureActionPreserve {
		t.Fatalf("action = %q (%s), want %q", decision.Action, decision.Reason, SignatureActionPreserve)
	}
	if got := GeminiReplaySignatureOrBypass(sig, SignatureBlockKindGeminiFunctionCall); got != sig {
		t.Fatalf("replay signature was rewritten: %q", got[:16])
	}
}

func TestInspectGeminiThoughtSignature_RejectsShortBareTinkEnvelope(t *testing.T) {
	// Below prefix + key id + auth-tag floor the payload is not a bounded
	// bare-Tink envelope and must degrade to the bypass decision instead of
	// being replayed verbatim.
	sig := testGeminiThoughtSignature(append([]byte{0x01, 0x8f, 0x3d}, make([]byte, 10)...))

	if _, err := InspectGeminiThoughtSignature(sig, GeminiThoughtSignatureValidationOptions{RequireKnownEnvelope: true}); err == nil {
		t.Fatal("short payload should not be a known bare-Tink envelope")
	}
	decision := DecideSignatureCompatibility(SignatureProviderGemini, sig, SignatureBlockKindGeminiFunctionCall)
	if decision.Action != SignatureActionReplaceWithGeminiBypass {
		t.Fatalf("action = %q, want %q", decision.Action, SignatureActionReplaceWithGeminiBypass)
	}
	if decision.ReplacementSignature != GeminiSkipThoughtSignatureValidator {
		t.Fatalf("replacement = %q, want %q", decision.ReplacementSignature, GeminiSkipThoughtSignatureValidator)
	}
}

func TestDetectSignatureProvider_VertexBareTinkNeverClaimsOtherFamilies(t *testing.T) {
	sig := testGeminiBareTinkSignature(405)
	// Block-kind scoping: on Claude targets the blob must not be read as a
	// Claude envelope; it stays a Gemini-shaped payload and Claude's own
	// decision path drops it.
	if got := DetectSignatureProviderForBlock(sig, SignatureBlockKindClaudeThinking); got != SignatureProviderGemini {
		t.Fatalf("Claude-thinking block detection = %q, want %q (bare-Tink stays Gemini-shaped)", got, SignatureProviderGemini)
	}
	if IsValidClaudeCAISSignature(sig) {
		t.Fatal("bare-Tink payload must not satisfy the Claude CAIS validator")
	}
}

func TestInspectGeminiThoughtSignature_BareTinkRequiresVertexKeyID(t *testing.T) {
	// The prefix byte alone matches ~1/256 of uniform random payloads, so an
	// unenveloped 0x01 blob with an unknown key id must not be claimed.
	payload := []byte{0x01, 0x69, 0x14, 0x7d, 0x13}
	for len(payload) < 405 {
		payload = append(payload, byte(0xA0+len(payload)%0x20))
	}
	sig := testGeminiThoughtSignature(payload)

	if IsGeminiVertexBareTinkSignature(sig) {
		t.Fatal("0x01 payload with a non-Vertex key id must not be a bare-Tink envelope")
	}
	if _, err := InspectGeminiThoughtSignature(sig, GeminiThoughtSignatureValidationOptions{RequireKnownEnvelope: true}); err == nil {
		t.Fatal("unknown key id must not be a known envelope")
	}
	if got := DetectSignatureProvider(sig); got == SignatureProviderGemini {
		t.Fatalf("DetectSignatureProvider = %q, must not claim Gemini", got)
	}
	if !IsGeminiVertexBareTinkSignature(testGeminiBareTinkSignature(405)) {
		t.Fatal("Vertex key id must be recognized")
	}
	if !IsGeminiVertexBareTinkSignature("gemini#" + testGeminiBareTinkSignature(405)) {
		t.Fatal("provider-prefixed Vertex signature must be recognized")
	}
}

func TestIsGeminiProtobufField2Signature(t *testing.T) {
	wrappedTink := testGemini3ThoughtSignature([]byte{0x01, 0x0c, 0x39, 0xd6, 0xc7, 0x34})
	wrappedUUID := testGemini3ThoughtSignature([]byte("e24830a7-5cd6-42fe-998b-ee539e72b9c3"))
	bareTink := testGeminiBareTinkSignature(405)

	if !IsGeminiProtobufField2Signature(wrappedTink) {
		t.Fatal("wrapped Tink field-2 signature must be recognized")
	}
	if !IsGeminiProtobufField2Signature("gemini#" + wrappedTink) {
		t.Fatal("provider-prefixed wrapped field-2 signature must be recognized")
	}
	if !IsGeminiProtobufField2Signature(wrappedUUID) {
		t.Fatal("wrapped UUID field-2 signature must be recognized")
	}
	if IsGeminiProtobufField2Signature(bareTink) {
		t.Fatal("Vertex bare-Tink signature must not be classified as protobuf_field_2")
	}
	if IsGeminiProtobufField2Signature("gemini#" + bareTink) {
		t.Fatal("provider-prefixed Vertex bare-Tink signature must not be classified as protobuf_field_2")
	}
	if IsGeminiProtobufField2Signature(GeminiSkipThoughtSignatureValidator) {
		t.Fatal("bypass sentinel must not be classified as protobuf_field_2")
	}
	if IsGeminiProtobufField2Signature("") || IsGeminiProtobufField2Signature("not-base64!") {
		t.Fatal("empty or invalid signature must not be classified as protobuf_field_2")
	}
}

func TestValidateGeminiFunctionCallPairing_AcceptsOutOfOrderIDMatchedParallelResponses(t *testing.T) {
	t.Run("distinct_tools_reversed", func(t *testing.T) {
		input := []byte(`{
			"contents": [
				{
					"role": "model",
					"parts": [
						{"functionCall": {"id": "call-bash", "name": "Bash", "args": {"cmd": "ls"}}},
						{"functionCall": {"id": "call-read", "name": "Read", "args": {"path": "a.go"}}}
					]
				},
				{
					"role": "user",
					"parts": [
						{"functionResponse": {"id": "call-read", "name": "Read", "response": {"result": "file"}}},
						{"functionResponse": {"id": "call-bash", "name": "Bash", "response": {"result": "ok"}}}
					]
				}
			]
		}`)
		if err := ValidateGeminiFunctionCallPairing(input); err != nil {
			t.Fatalf("out-of-order ID-matched parallel responses should pass: %v", err)
		}
	})

	t.Run("same_tool_name_permuted", func(t *testing.T) {
		input := []byte(`{
			"contents": [
				{
					"role": "model",
					"parts": [
						{"functionCall": {"id": "call-1", "name": "web_search", "args": {"q": "a"}}},
						{"functionCall": {"id": "call-2", "name": "web_search", "args": {"q": "b"}}},
						{"functionCall": {"id": "call-3", "name": "web_search", "args": {"q": "c"}}}
					]
				},
				{
					"role": "user",
					"parts": [
						{"functionResponse": {"id": "call-3", "name": "web_search", "response": {"result": "r3"}}},
						{"functionResponse": {"id": "call-1", "name": "web_search", "response": {"result": "r1"}}},
						{"functionResponse": {"id": "call-2", "name": "web_search", "response": {"result": "r2"}}}
					]
				}
			]
		}`)
		if err := ValidateGeminiFunctionCallPairing(input); err != nil {
			t.Fatalf("permuted same-name ID-matched parallel responses should pass: %v", err)
		}
	})
}

func TestValidateGeminiFunctionCallPairing_RejectsInvalidOutOfOrderParallelResponses(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantErr string
	}{
		{
			name: "duplicate_response_id",
			input: `{
				"contents": [
					{"role": "model", "parts": [
						{"functionCall": {"id": "call-1", "name": "Bash", "args": {}}},
						{"functionCall": {"id": "call-2", "name": "Read", "args": {}}}
					]},
					{"role": "user", "parts": [
						{"functionResponse": {"id": "call-1", "name": "Bash", "response": {}}},
						{"functionResponse": {"id": "call-1", "name": "Bash", "response": {}}}
					]}
				]
			}`,
			wantErr: "does not match functionCall.id",
		},
		{
			name: "wrong_name_for_matched_id",
			input: `{
				"contents": [
					{"role": "model", "parts": [
						{"functionCall": {"id": "call-1", "name": "Bash", "args": {}}},
						{"functionCall": {"id": "call-2", "name": "Read", "args": {}}}
					]},
					{"role": "user", "parts": [
						{"functionResponse": {"id": "call-2", "name": "Bash", "response": {}}},
						{"functionResponse": {"id": "call-1", "name": "Read", "response": {}}}
					]}
				]
			}`,
			wantErr: "does not match functionCall.name",
		},
		{
			name: "missing_id_in_parallel_responses",
			input: `{
				"contents": [
					{"role": "model", "parts": [
						{"functionCall": {"id": "call-1", "name": "Bash", "args": {}}},
						{"functionCall": {"id": "call-2", "name": "Read", "args": {}}}
					]},
					{"role": "user", "parts": [
						{"functionResponse": {"id": "call-2", "name": "Read", "response": {}}},
						{"functionResponse": {"name": "Bash", "response": {}}}
					]}
				]
			}`,
			wantErr: "missing functionResponse.id",
		},
		{
			name: "idless_calls_remain_positional",
			input: `{
				"contents": [
					{"role": "model", "parts": [
						{"functionCall": {"name": "Bash", "args": {}}},
						{"functionCall": {"name": "Read", "args": {}}}
					]},
					{"role": "user", "parts": [
						{"functionResponse": {"name": "Read", "response": {}}},
						{"functionResponse": {"name": "Bash", "response": {}}}
					]}
				]
			}`,
			wantErr: "does not match functionCall.name",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateGeminiFunctionCallPairing([]byte(tc.input))
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("ValidateGeminiFunctionCallPairing() err = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func BenchmarkValidateGeminiFunctionCallPairingParallel(b *testing.B) {
	aligned := []byte(`{"contents":[{"role":"model","parts":[{"functionCall":{"id":"call-1","name":"Bash","args":{}}},{"functionCall":{"id":"call-2","name":"Read","args":{}}}]},{"role":"user","parts":[{"functionResponse":{"id":"call-1","name":"Bash","response":{"result":"ok"}}},{"functionResponse":{"id":"call-2","name":"Read","response":{"result":"file"}}}]}]}`)
	outOfOrder := []byte(`{"contents":[{"role":"model","parts":[{"functionCall":{"id":"call-1","name":"Bash","args":{}}},{"functionCall":{"id":"call-2","name":"Read","args":{}}}]},{"role":"user","parts":[{"functionResponse":{"id":"call-2","name":"Read","response":{"result":"file"}}},{"functionResponse":{"id":"call-1","name":"Bash","response":{"result":"ok"}}}]}]}`)

	b.Run("aligned", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			if err := ValidateGeminiFunctionCallPairing(aligned); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("out_of_order", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			if err := ValidateGeminiFunctionCallPairing(outOfOrder); err != nil {
				b.Fatal(err)
			}
		}
	})
}
