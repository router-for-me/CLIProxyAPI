package gemini

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/ojson"
)

func opaqueBase64SigWithLeadingByte(first byte) string {
	raw := []byte{
		first, 0xed, 0x36, 0x63, 0xcf, 0x6c, 0xe2, 0x03,
		0x87, 0x78, 0x5b, 0x23, 0x52, 0x7d, 0xbe, 0x44,
	}
	return base64.StdEncoding.EncodeToString(raw)
}

func TestConvertClaudeResponseToGemini_CompatThoughtSignature(t *testing.T) {
	sigA := opaqueBase64SigWithLeadingByte(0x86) // 'h'
	sigB := opaqueBase64SigWithLeadingByte(0x3e) // 'P'
	sigNonBase64 := "opaque-non-base64-sig-v1"
	sigPrefixed := "claude#opaque-prefixed-sig"
	sigUnpadded := base64.RawStdEncoding.EncodeToString([]byte("unpadded-compat-sig"))
	sigCarrierCollision := base64.StdEncoding.EncodeToString([]byte(claudeGeminiCompatSignatureCarrierPrefix + "literal"))

	t.Run("carrier_encode_decode_roundtrip", func(t *testing.T) {
		cases := []struct {
			name        string
			input       string
			expectExact bool
		}{
			{name: "standard_base64_0x86", input: sigA, expectExact: true},
			{name: "standard_base64_0x3e", input: sigB, expectExact: true},
			{name: "non_base64", input: sigNonBase64, expectExact: false},
			{name: "provider_prefixed", input: sigPrefixed, expectExact: false},
			{name: "unpadded_base64", input: sigUnpadded, expectExact: false},
			{name: "carrier_prefix_collision", input: sigCarrierCollision, expectExact: false},
			{name: "leading_trailing_whitespace", input: " opaque-token ", expectExact: false},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				encoded := encodeClaudeGeminiCompatThoughtSignature(tc.input)
				if encoded == "" {
					t.Fatalf("encoded signature unexpectedly empty for %q", tc.input)
				}
				decodedWire, errDecode := base64.StdEncoding.DecodeString(encoded)
				if errDecode != nil || base64.StdEncoding.EncodeToString(decodedWire) != encoded {
					t.Fatalf("encoded wire value %q is not canonical standard base64: %v", encoded, errDecode)
				}
				if tc.expectExact && encoded != tc.input {
					t.Fatalf("encoded = %q, want verbatim %q", encoded, tc.input)
				}
				if got := decodeClaudeGeminiCompatThoughtSignature(encoded); got != tc.input {
					t.Fatalf("decoded = %q, want %q", got, tc.input)
				}
			})
		}
		if got := encodeClaudeGeminiCompatThoughtSignature(""); got != "" {
			t.Fatalf("empty signature encoded as %q", got)
		}
		if got := encodeClaudeGeminiCompatThoughtSignature("   "); got != "" {
			t.Fatalf("whitespace signature encoded as %q", got)
		}
		if got := encodeClaudeGeminiCompatThoughtSignature("cpa:commentary:v1"); got != "" {
			t.Fatalf("commentary marker should be rejected, got %q", got)
		}
		if got := decodeClaudeGeminiCompatThoughtSignature("cpa:commentary:v1"); got != "" {
			t.Fatalf("commentary marker should be rejected on decode, got %q", got)
		}
	})

	t.Run("stream_interleaved_thinking_and_parallel_tool_calls", func(t *testing.T) {
		ctx := WithCompatThoughtSignature(context.Background(), true)
		var param any
		events := []string{
			`data: {"type":"message_start","message":{"id":"msg_1","model":"gemini-4-neon-cc-format","usage":{"input_tokens":10,"output_tokens":0}}}`,
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
			fmt.Sprintf(`data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":%q}}`, sigA),
			`data: {"type":"content_block_stop","index":0}`,
			`data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"call_1","name":"tool_a","input":{}}}`,
			`data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"x\":1}"}}`,
			`data: {"type":"content_block_stop","index":1}`,
			`data: {"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"call_2","name":"tool_b","input":{}}}`,
			`data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"x\":2}"}}`,
			`data: {"type":"content_block_stop","index":2}`,
			fmt.Sprintf(`data: {"type":"content_block_start","index":3,"content_block":{"type":"thinking","thinking":"","signature":%q}}`, sigB),
			`data: {"type":"content_block_stop","index":3}`,
			`data: {"type":"content_block_start","index":4,"content_block":{"type":"tool_use","id":"call_3","name":"tool_c","input":{}}}`,
			`data: {"type":"content_block_stop","index":4}`,
		}

		var fcSigs []string
		var thoughtSigs []string
		for _, event := range events {
			for _, out := range ConvertClaudeResponseToGemini(ctx, "gemini-4-neon-cc-format", nil, nil, []byte(event), &param) {
				for _, part := range ojson.GetBytesNoCopy(out, "candidates.0.content.parts").Array() {
					if part.Get("thought").Bool() && part.Get("thoughtSignature").Exists() {
						thoughtSigs = append(thoughtSigs, part.Get("thoughtSignature").String())
					}
					if part.Get("functionCall").Exists() {
						fcSigs = append(fcSigs, part.Get("thoughtSignature").String())
					}
				}
			}
		}
		if len(thoughtSigs) != 2 || thoughtSigs[0] != sigA || thoughtSigs[1] != sigB {
			t.Fatalf("thoughtSigs = %v, want [%s %s]", thoughtSigs, sigA, sigB)
		}
		if len(fcSigs) != 3 || fcSigs[0] != sigA || fcSigs[1] != "" || fcSigs[2] != sigB {
			t.Fatalf("fcSigs = %v, want [%s %q %s]", fcSigs, sigA, "", sigB)
		}
	})

	t.Run("stream_start_signature_and_thinking_text_roundtrip_without_duplicate", func(t *testing.T) {
		ctx := WithCompatThoughtSignature(context.Background(), true)
		var param any
		events := []string{
			`data: {"type":"message_start","message":{"id":"msg_start_sig","model":"gemini-4-neon-cc-format","usage":{"input_tokens":10,"output_tokens":0}}}`,
			fmt.Sprintf(`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"Initial ","signature":%q}}`, sigNonBase64),
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"Need weather"}}`,
			`data: {"type":"content_block_stop","index":0}`,
			`data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"call_1","name":"weather","input":{}}}`,
			`data: {"type":"content_block_stop","index":1}`,
		}

		var emittedParts []string
		for _, event := range events {
			for _, out := range ConvertClaudeResponseToGemini(ctx, "gemini-4-neon-cc-format", nil, nil, []byte(event), &param) {
				for _, part := range ojson.GetBytesNoCopy(out, "candidates.0.content.parts").Array() {
					emittedParts = append(emittedParts, part.Raw)
				}
			}
		}

		turn2Req := []byte(fmt.Sprintf(`{
			"contents":[
				{"role":"user","parts":[{"text":"Weather?"}]},
				{"role":"model","parts":[%s]},
				{"role":"user","parts":[{"functionResponse":{"id":"call_1","name":"weather","response":{"ok":true}}}]}
			]
		}`, strings.Join(emittedParts, ",")))
		turn2Out, errReq := ConvertGeminiRequestToClaudeWithCompat("gemini-4-neon-cc-format", turn2Req, true)
		if errReq != nil {
			t.Fatalf("ConvertGeminiRequestToClaudeWithCompat failed: %v", errReq)
		}
		blocks := ojson.GetBytesNoCopy(turn2Out, "messages.1.content").Array()
		if len(blocks) != 2 {
			t.Fatalf("turn2 blocks len = %d, want 2 ([thinking, tool_use]); emitted=%v out=%s", len(blocks), emittedParts, turn2Out)
		}
		if blocks[0].Get("type").String() != "thinking" ||
			blocks[0].Get("thinking").String() != "Initial Need weather" ||
			blocks[0].Get("signature").String() != sigNonBase64 {
			t.Fatalf("blocks[0] = %s, want single thinking block with full text and signature", blocks[0].Raw)
		}
		if blocks[1].Get("type").String() != "tool_use" || blocks[1].Get("id").String() != "call_1" {
			t.Fatalf("blocks[1] = %s, want tool_use call_1", blocks[1].Raw)
		}
	})

	t.Run("nonstream_native_claude_json_compat_vs_default", func(t *testing.T) {
		nativeJSON := []byte(fmt.Sprintf(`{
			"id":"msg_native",
			"type":"message",
			"role":"assistant",
			"model":"gemini-4-neon-cc-format",
			"content":[
				{"type":"thinking","thinking":"Inspect weather","signature":%q},
				{"type":"tool_use","id":"call_1","name":"get_weather","input":{"city":"Tokyo"}},
				{"type":"tool_use","id":"call_2","name":"get_time","input":{"city":"Tokyo"}}
			],
			"stop_reason":"tool_use",
			"usage":{"input_tokens":50,"output_tokens":20}
		}`, sigA))

		compatOut := ConvertClaudeResponseToGeminiNonStream(WithCompatThoughtSignature(context.Background(), true), "gemini-4-neon-cc-format", nil, nil, nativeJSON, nil)
		parts := ojson.GetBytesNoCopy(compatOut, "candidates.0.content.parts").Array()
		if len(parts) != 3 {
			t.Fatalf("compat nonstream parts len = %d, want 3; out=%s", len(parts), compatOut)
		}
		if !parts[0].Get("thought").Bool() || parts[0].Get("text").String() != "Inspect weather" || parts[0].Get("thoughtSignature").String() != sigA {
			t.Fatalf("parts[0] = %s, want thought+text+sigA", parts[0].Raw)
		}
		if parts[1].Get("functionCall.name").String() != "get_weather" || parts[1].Get("thoughtSignature").String() != sigA {
			t.Fatalf("parts[1] = %s, want get_weather with thoughtSignature", parts[1].Raw)
		}
		if parts[2].Get("functionCall.name").String() != "get_time" || parts[2].Get("thoughtSignature").Exists() {
			t.Fatalf("parts[2] = %s, want get_time without duplicate thoughtSignature", parts[2].Raw)
		}

		defaultOut := ConvertClaudeResponseToGeminiNonStream(context.Background(), "gemini-4-neon-cc-format", nil, nil, nativeJSON, nil)
		for _, part := range ojson.GetBytesNoCopy(defaultOut, "candidates.0.content.parts").Array() {
			if part.Get("thoughtSignature").Exists() {
				t.Fatalf("default nonstream should omit unknown opaque signature, got %s", part.Raw)
			}
		}
	})

	t.Run("nonstream_consecutive_thinking_blocks_preserve_per_block_signatures_and_noncompat_unchanged", func(t *testing.T) {
		consecutiveNativeJSON := []byte(fmt.Sprintf(`{
			"id":"msg_consecutive",
			"type":"message",
			"role":"assistant",
			"model":"gemini-4-neon-cc-format",
			"content":[
				{"type":"thinking","thinking":"First","signature":%q},
				{"type":"thinking","thinking":"Second","signature":%q},
				{"type":"tool_use","id":"call_1","name":"lookup","input":{}}
			],
			"stop_reason":"tool_use",
			"usage":{"input_tokens":50,"output_tokens":20}
		}`, sigA, sigB))

		compatOut := ConvertClaudeResponseToGeminiNonStream(WithCompatThoughtSignature(context.Background(), true), "gemini-4-neon-cc-format", nil, nil, consecutiveNativeJSON, nil)
		parts := ojson.GetBytesNoCopy(compatOut, "candidates.0.content.parts").Array()
		if len(parts) != 3 {
			t.Fatalf("compat consecutive parts len = %d, want 3; out=%s", len(parts), compatOut)
		}
		if parts[0].Get("text").String() != "First" || parts[0].Get("thoughtSignature").String() != sigA {
			t.Fatalf("parts[0] = %s, want First + sigA", parts[0].Raw)
		}
		if parts[1].Get("text").String() != "Second" || parts[1].Get("thoughtSignature").String() != sigB {
			t.Fatalf("parts[1] = %s, want Second + sigB", parts[1].Raw)
		}
		if parts[2].Get("functionCall.name").String() != "lookup" || parts[2].Get("thoughtSignature").String() != sigB {
			t.Fatalf("parts[2] = %s, want lookup + sigB", parts[2].Raw)
		}

		// Replay into Turn 2 must preserve both thinking blocks with exact text-to-signature binding.
		turn2Req := []byte(fmt.Sprintf(`{
			"contents":[
				{"role":"user","parts":[{"text":"Go"}]},
				{"role":"model","parts":[%s,%s,%s]},
				{"role":"user","parts":[{"functionResponse":{"id":"call_1","name":"lookup","response":{"ok":true}}}]}
			]
		}`, parts[0].Raw, parts[1].Raw, parts[2].Raw))
		turn2Out, errReq := ConvertGeminiRequestToClaudeWithCompat("gemini-4-neon-cc-format", turn2Req, true)
		if errReq != nil {
			t.Fatalf("ConvertGeminiRequestToClaudeWithCompat failed: %v", errReq)
		}
		assistantBlocks := ojson.GetBytesNoCopy(turn2Out, "messages.1.content").Array()
		if len(assistantBlocks) != 3 {
			t.Fatalf("turn2 assistant blocks len = %d, want 3; out=%s", len(assistantBlocks), turn2Out)
		}
		if assistantBlocks[0].Get("thinking").String() != "First" || assistantBlocks[0].Get("signature").String() != sigA {
			t.Fatalf("turn2 block[0] = %s", assistantBlocks[0].Raw)
		}
		if assistantBlocks[1].Get("thinking").String() != "Second" || assistantBlocks[1].Get("signature").String() != sigB {
			t.Fatalf("turn2 block[1] = %s", assistantBlocks[1].Raw)
		}
		if assistantBlocks[2].Get("type").String() != "tool_use" || assistantBlocks[2].Get("id").String() != "call_1" {
			t.Fatalf("turn2 block[2] = %s", assistantBlocks[2].Raw)
		}

		// Non-compat mode must preserve original consolidateParts behavior for two recognized Gemini signatures.
		const validGeminiSig1 = "EjQKMgEMOdbHO0Gd+c9Mxk4ELwPGbpCEcp2mFfYYLix2UVtBH3fL8GECc4+JITVnHF4qZDsA"
		const validGeminiSig2 = "EggKBgEMOdbHNA=="
		validConsecutiveJSON := []byte(fmt.Sprintf(`{
			"id":"msg_noncompat_consecutive",
			"type":"message",
			"role":"assistant",
			"model":"claude-sonnet-4-6",
			"content":[
				{"type":"thinking","thinking":"First","signature":%q},
				{"type":"thinking","thinking":"Second","signature":%q}
			],
			"stop_reason":"end_turn",
			"usage":{"input_tokens":10,"output_tokens":5}
		}`, validGeminiSig1, validGeminiSig2))
		nonCompatOut := ConvertClaudeResponseToGeminiNonStream(context.Background(), "claude-sonnet-4-6", nil, nil, validConsecutiveJSON, nil)
		nonCompatParts := ojson.GetBytesNoCopy(nonCompatOut, "candidates.0.content.parts").Array()
		if len(nonCompatParts) != 1 || nonCompatParts[0].Get("text").String() != "FirstSecond" || nonCompatParts[0].Get("thoughtSignature").String() != validGeminiSig2 {
			t.Fatalf("non-compat consecutive thinking behavior changed: parts=%s", ojson.GetBytesNoCopy(nonCompatOut, "candidates.0.content.parts").Raw)
		}
	})
}

func TestConvertGeminiRequestToClaudeWithCompat_ThoughtSignatures(t *testing.T) {
	sigA := opaqueBase64SigWithLeadingByte(0x86)
	sigB := opaqueBase64SigWithLeadingByte(0x0f)

	t.Run("variant3_deduplicates_matching_thought_and_functionCall_signature", func(t *testing.T) {
		req := []byte(fmt.Sprintf(`{
			"systemInstruction":{"parts":[{"thought":true,"text":"ignored sys thought","thoughtSignature":%q},{"text":"You are helpful"}]},
			"contents":[
				{"role":"user","parts":[{"thought":true,"text":"ignored user thought","thoughtSignature":%q},{"text":"Weather in Tokyo?"}]},
				{"role":"model","parts":[
					{"thought":true,"text":"Step 1: ","thoughtSignature":""},
					{"thought":true,"text":"call weather","thoughtSignature":%q},
					{"thoughtSignature":%q,"functionCall":{"id":"call_1","name":"get_weather","args":{"city":"Tokyo"}}},
					{"functionCall":{"id":"call_2","name":"get_time","args":{"city":"Tokyo"}}}
				]},
				{"role":"user","parts":[
					{"functionResponse":{"id":"call_1","name":"get_weather","response":{"result":"18C"}}},
					{"functionResponse":{"id":"call_2","name":"get_time","response":{"result":"16:00"}}}
				]}
			]
		}`, sigA, sigA, sigA, sigA))

		out, err := ConvertGeminiRequestToClaudeWithCompat("gemini-4-neon-cc-format", req, true)
		if err != nil {
			t.Fatalf("ConvertGeminiRequestToClaudeWithCompat failed: %v", err)
		}
		for _, msgIdx := range []string{"0", "1"} {
			for _, block := range ojson.GetBytesNoCopy(out, "messages."+msgIdx+".content").Array() {
				if block.Get("type").String() == "thinking" {
					t.Fatalf("system/user message %s must not include thinking block: %s", msgIdx, out)
				}
			}
		}
		assistantBlocks := ojson.GetBytesNoCopy(out, "messages.2.content").Array()
		if len(assistantBlocks) != 3 {
			t.Fatalf("assistant blocks len = %d, want 3; out=%s", len(assistantBlocks), out)
		}
		if assistantBlocks[0].Get("type").String() != "thinking" ||
			assistantBlocks[0].Get("thinking").String() != "Step 1: call weather" ||
			assistantBlocks[0].Get("signature").String() != sigA {
			t.Fatalf("assistantBlocks[0] = %s", assistantBlocks[0].Raw)
		}
		if assistantBlocks[1].Get("type").String() != "tool_use" || assistantBlocks[2].Get("type").String() != "tool_use" {
			t.Fatalf("expected two tool_use blocks after thinking, got %s", ojson.GetBytesNoCopy(out, "messages.2.content").Raw)
		}
	})

	t.Run("unsigned_thought_merges_with_following_functionCall_signature_and_snake_case", func(t *testing.T) {
		req := []byte(fmt.Sprintf(`{
			"contents":[
				{"role":"user","parts":[{"text":"Hi"}]},
				{"role":"model","parts":[
					{"thought":true,"text":"Need tool"},
					{"thought_signature":%q,"functionCall":{"id":"call_1","name":"lookup","args":{}}},
					{"thought":true,"text":"Next step","thoughtSignature":%q},
					{"functionCall":{"id":"call_2","name":"finish","args":{}},"thoughtSignature":%q}
				]},
				{"role":"user","parts":[
					{"functionResponse":{"id":"call_1","name":"lookup","response":{"ok":true}}},
					{"functionResponse":{"id":"call_2","name":"finish","response":{"ok":true}}}
				]}
			]
		}`, sigA, sigB, sigB))

		out, err := ConvertGeminiRequestToClaudeWithCompat("gemini-4-neon-cc-format", req, true)
		if err != nil {
			t.Fatalf("ConvertGeminiRequestToClaudeWithCompat failed: %v", err)
		}
		blocks := ojson.GetBytesNoCopy(out, "messages.1.content").Array()
		if len(blocks) != 4 {
			t.Fatalf("blocks len = %d, want 4 ([thinking A, thinking B, tool 1, tool 2]); out=%s", len(blocks), out)
		}
		if blocks[0].Get("thinking").String() != "Need tool" || blocks[0].Get("signature").String() != sigA {
			t.Fatalf("blocks[0] = %s", blocks[0].Raw)
		}
		if blocks[1].Get("thinking").String() != "Next step" || blocks[1].Get("signature").String() != sigB {
			t.Fatalf("blocks[1] = %s", blocks[1].Raw)
		}
		if blocks[2].Get("type").String() != "tool_use" || blocks[2].Get("id").String() != "call_1" {
			t.Fatalf("blocks[2] = %s", blocks[2].Raw)
		}
		if blocks[3].Get("type").String() != "tool_use" || blocks[3].Get("id").String() != "call_2" {
			t.Fatalf("blocks[3] = %s", blocks[3].Raw)
		}
	})

	t.Run("functionCall_only_and_standalone_signature_and_multi_turn_reset", func(t *testing.T) {
		req := []byte(fmt.Sprintf(`{
			"contents":[
				{"role":"user","parts":[{"text":"Turn 1"}]},
				{"role":"model","parts":[{"thoughtSignature":%q},{"functionCall":{"id":"call_1","name":"ping","args":{}},"thoughtSignature":%q}]},
				{"role":"user","parts":[{"functionResponse":{"id":"call_1","name":"ping","response":{"ok":true}}}]},
				{"role":"model","parts":[{"text":"Done","thoughtSignature":%q}]}
			]
		}`, sigA, sigA, sigA))

		out, err := ConvertGeminiRequestToClaudeWithCompat("gemini-4-neon-cc-format", req, true)
		if err != nil {
			t.Fatalf("ConvertGeminiRequestToClaudeWithCompat failed: %v", err)
		}
		msg1 := ojson.GetBytesNoCopy(out, "messages.1.content").Array()
		if len(msg1) != 2 || msg1[0].Get("type").String() != "thinking" || msg1[0].Get("signature").String() != sigA || msg1[1].Get("type").String() != "tool_use" {
			t.Fatalf("messages.1.content = %s", ojson.GetBytesNoCopy(out, "messages.1.content").Raw)
		}
		msg3 := ojson.GetBytesNoCopy(out, "messages.3.content").Array()
		if len(msg3) != 2 || msg3[0].Get("type").String() != "thinking" || msg3[0].Get("signature").String() != sigA || msg3[1].Get("type").String() != "text" {
			t.Fatalf("messages.3.content = %s", ojson.GetBytesNoCopy(out, "messages.3.content").Raw)
		}
	})

	t.Run("default_non_compat_keeps_dropping_thoughts_and_signatures", func(t *testing.T) {
		req := []byte(fmt.Sprintf(`{
			"contents":[
				{"role":"user","parts":[{"text":"Turn 1"}]},
				{"role":"model","parts":[
					{"thought":true,"text":"Secret","thoughtSignature":%q},
					{"functionCall":{"id":"call_1","name":"ping","args":{}},"thoughtSignature":%q}
				]}
			]
		}`, sigA, sigA))
		out, err := ConvertGeminiRequestToClaude("gemini-4-neon-cc-format", req, true)
		if err != nil {
			t.Fatalf("ConvertGeminiRequestToClaude failed: %v", err)
		}
		if strings.Contains(string(out), `"type":"thinking"`) || strings.Contains(string(out), sigA) {
			t.Fatalf("non-compat request translation should drop thoughts and signatures, got %s", out)
		}
	})
}
