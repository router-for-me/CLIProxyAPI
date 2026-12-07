package gemini

import (
	"fmt"
	"strings"
	"testing"

	"github.com/MoeForge/moego/base64"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/signature"
	"google.golang.org/protobuf/encoding/protowire"
)

func TestConvertGeminiRequestToAntigravity_ReplacesClientSignatureOnFunctionCall(t *testing.T) {
	// Client signatures on Gemini function calls are not portable to Antigravity.
	validSignature := "abc123validSignature1234567890123456789012345678901234567890"
	inputJSON := []byte(fmt.Sprintf(`{
		"model": "gemini-3-pro-preview",
		"contents": [
			{
				"role": "model",
				"parts": [
					{"functionCall": {"name": "test_tool", "args": {}}, "thoughtSignature": "%s"}
				]
			}
		]
	}`, validSignature))

	output, _ := ConvertGeminiRequestToAntigravity("gemini-3-pro-preview", inputJSON, false)
	outputStr := string(output)

	parts := ojson.Get(outputStr, "request.contents.0.parts").Array()
	if len(parts) != 1 {
		t.Fatalf("Expected 1 part, got %d", len(parts))
	}

	sig := parts[0].Get("thoughtSignature").String()
	expectedSig := "skip_thought_signature_validator"
	if sig != expectedSig {
		t.Errorf("Expected thoughtSignature '%s', got '%s'", expectedSig, sig)
	}
}

func TestConvertGeminiRequestToAntigravity_DropsIncompatibleClientSignatureOnTextPart(t *testing.T) {
	validSignature := "abc123validSignature1234567890123456789012345678901234567890"
	inputJSON := []byte(fmt.Sprintf(`{
		"model": "gemini-3-pro-preview",
		"contents": [
			{
				"role": "model",
				"parts": [
					{"text": "previous answer", "thoughtSignature": "%s"}
				]
			}
		]
	}`, validSignature))

	output, _ := ConvertGeminiRequestToAntigravity("gemini-3-pro-preview", inputJSON, false)
	if signature := ojson.GetBytesNoCopy(output, "request.contents.0.parts.0.thoughtSignature"); signature.Exists() {
		t.Fatalf("incompatible text signature should be dropped, got %s", signature.Raw)
	}
}

func TestConvertGeminiRequestToAntigravity_LeavesUnsignedThoughtPartUnsigned(t *testing.T) {
	inputJSON := []byte(`{
		"model": "gemini-3-pro-preview",
		"contents": [
			{
				"role": "model",
				"parts": [
					{"thought": "internal reasoning"}
				]
			}
		]
	}`)

	output, _ := ConvertGeminiRequestToAntigravity("gemini-3-pro-preview", inputJSON, false)
	if signature := ojson.GetBytesNoCopy(output, "request.contents.0.parts.0.thoughtSignature"); signature.Exists() {
		t.Fatalf("unsigned thought should remain unsigned, got %s", signature.Raw)
	}
}

func TestConvertGeminiRequestToAntigravity_SkipsUppercaseClaudeModel(t *testing.T) {
	inputJSON := []byte(`{
		"model": "Claude-Test",
		"contents": [
			{
				"role": "model",
				"parts": [
					{"functionCall": {"name": "test_tool", "args": {}}}
				]
			}
		]
	}`)

	output, _ := ConvertGeminiRequestToAntigravity("Claude-Test", inputJSON, false)
	outputStr := string(output)

	if sig := ojson.Get(outputStr, "request.contents.0.parts.0.thoughtSignature"); sig.Exists() {
		t.Fatalf("Expected no thoughtSignature for Claude model, got %s", sig.Raw)
	}
}

func TestConvertGeminiRequestToAntigravity_ClaudeModelNormalizesStrictClaudeThoughtSignature(t *testing.T) {
	nativeSig := testAntigravityGeminiClaudeSignature(t)
	expectedSig, ok := signature.CompatibleAntigravityClaudeThinkingSignature(nativeSig)
	if !ok {
		t.Fatal("test Claude signature should be compatible with Antigravity Claude")
	}

	inputJSON := []byte(`{
		"model": "claude-opus-4-6-thinking",
		"contents": [
			{
				"role": "model",
				"parts": [
					{"text": "internal reasoning", "thought": true, "thoughtSignature": "` + nativeSig + `"},
					{"text": "visible answer"}
				]
			},
			{
				"role": "user",
				"parts": [{"text": "continue"}]
			}
		]
	}`)

	output, _ := ConvertGeminiRequestToAntigravity("claude-opus-4-6-thinking", inputJSON, false)

	part := ojson.GetBytesNoCopy(output, "request.contents.0.parts.0")
	if !part.Get("thought").Bool() {
		t.Fatalf("first part should remain thought. Output: %s", output)
	}
	if got := part.Get("thoughtSignature").String(); got != expectedSig {
		t.Fatalf("thoughtSignature = %q, want %q. Output: %s", got, expectedSig, output)
	}
}

func TestConvertGeminiRequestToAntigravity_ClaudeModelDropsNonStrictEPrefixThoughtSignature(t *testing.T) {
	looseEPrefix := base64.StdEncoding.EncodeToString([]byte{0x12, 0x01, 0x02})
	if looseEPrefix[0] != 'E' {
		t.Fatalf("test signature should start with E, got %q", looseEPrefix[:1])
	}

	inputJSON := []byte(`{
		"model": "claude-opus-4-6-thinking",
		"contents": [
			{
				"role": "model",
				"parts": [
					{"text": "must not reach Claude", "thought": true, "thoughtSignature": "` + looseEPrefix + `"},
					{"text": "visible answer"}
				]
			},
			{
				"role": "user",
				"parts": [{"text": "continue"}]
			}
		]
	}`)

	output, _ := ConvertGeminiRequestToAntigravity("claude-opus-4-6-thinking", inputJSON, false)

	if ojson.GetBytesNoCopy(output, `request.contents.#.parts.#(thought=true)#`).Int() != 0 {
		t.Fatalf("non-strict E-prefix thought block should be dropped. Output: %s", output)
	}
	if got := ojson.GetBytesNoCopy(output, "request.contents.0.parts.0.text").String(); got != "visible answer" {
		t.Fatalf("visible text = %q, want visible answer. Output: %s", got, output)
	}
}

func TestConvertGeminiRequestToAntigravity_ClaudeModelDropsEmptyThoughtText(t *testing.T) {
	nativeSig := testAntigravityGeminiClaudeSignature(t)
	inputJSON := []byte(`{
		"model": "claude-opus-4-6-thinking",
		"contents": [
			{
				"role": "model",
				"parts": [
					{"text": "", "thought": true, "thoughtSignature": "` + nativeSig + `"},
					{"text": "visible answer"}
				]
			},
			{
				"role": "user",
				"parts": [{"text": "continue"}]
			}
		]
	}`)

	output, _ := ConvertGeminiRequestToAntigravity("claude-opus-4-6-thinking", inputJSON, false)

	if ojson.GetBytesNoCopy(output, `request.contents.#.parts.#(thought=true)#`).Int() != 0 {
		t.Fatalf("empty-text thought block should be dropped for Antigravity Claude. Output: %s", output)
	}
	if got := ojson.GetBytesNoCopy(output, "request.contents.0.parts.0.text").String(); got != "visible answer" {
		t.Fatalf("visible text = %q, want visible answer. Output: %s", got, output)
	}
}

func TestConvertGeminiRequestToAntigravity_ClaudeModelStripsUnneededFunctionCallSignature(t *testing.T) {
	nativeSig := testAntigravityGeminiClaudeSignature(t)
	inputJSON := []byte(`{
		"model": "claude-opus-4-6-thinking",
		"contents": [
			{
				"role": "model",
				"parts": [
					{"functionCall": {"name": "test_tool", "args": {}}, "thoughtSignature": "` + nativeSig + `"}
				]
			}
		]
	}`)

	output, _ := ConvertGeminiRequestToAntigravity("claude-opus-4-6-thinking", inputJSON, false)

	part := ojson.GetBytesNoCopy(output, "request.contents.0.parts.0")
	if !part.Get("functionCall").Exists() {
		t.Fatalf("functionCall should be preserved. Output: %s", output)
	}
	if part.Get("thoughtSignature").Exists() {
		t.Fatalf("functionCall thoughtSignature should be stripped for Claude target. Output: %s", output)
	}
}

func TestConvertGeminiRequestToAntigravity_AddSkipSentinelToFunctionCall(t *testing.T) {
	// functionCall without signature should get skip_thought_signature_validator
	inputJSON := []byte(`{
		"model": "gemini-3-pro-preview",
		"contents": [
			{
				"role": "model",
				"parts": [
					{"functionCall": {"name": "test_tool", "args": {}}}
				]
			}
		]
	}`)

	output, _ := ConvertGeminiRequestToAntigravity("gemini-3-pro-preview", inputJSON, false)
	outputStr := string(output)

	// Check that skip_thought_signature_validator is added to functionCall
	sig := ojson.Get(outputStr, "request.contents.0.parts.0.thoughtSignature").String()
	expectedSig := "skip_thought_signature_validator"
	if sig != expectedSig {
		t.Errorf("Expected skip sentinel '%s', got '%s'", expectedSig, sig)
	}
}

func testAntigravityGeminiClaudeSignature(t *testing.T) string {
	t.Helper()
	channelBlock := []byte{}
	channelBlock = protowire.AppendTag(channelBlock, 1, protowire.VarintType)
	channelBlock = protowire.AppendVarint(channelBlock, 12)
	channelBlock = protowire.AppendTag(channelBlock, 2, protowire.VarintType)
	channelBlock = protowire.AppendVarint(channelBlock, 2)
	channelBlock = protowire.AppendTag(channelBlock, 6, protowire.BytesType)
	channelBlock = protowire.AppendString(channelBlock, "claude-sonnet-4-6")

	container := []byte{}
	container = protowire.AppendTag(container, 1, protowire.BytesType)
	container = protowire.AppendBytes(container, channelBlock)

	payload := []byte{}
	payload = protowire.AppendTag(payload, 2, protowire.BytesType)
	payload = protowire.AppendBytes(payload, container)
	payload = protowire.AppendTag(payload, 3, protowire.VarintType)
	payload = protowire.AppendVarint(payload, 1)
	return base64.StdEncoding.EncodeToString(payload)
}

func TestConvertGeminiRequestToAntigravity_ParallelFunctionCallsOnlyFirstGetsSentinel(t *testing.T) {
	inputJSON := []byte(`{
		"model": "gemini-3-pro-preview",
		"contents": [
			{
				"role": "model",
				"parts": [
					{"functionCall": {"name": "tool_one", "args": {"a": "1"}}},
					{"functionCall": {"name": "tool_two", "args": {"b": "2"}}}
				]
			}
		]
	}`)

	output, _ := ConvertGeminiRequestToAntigravity("gemini-3-pro-preview", inputJSON, false)
	parts := ojson.GetBytesNoCopy(output, "request.contents.0.parts").Array()
	if len(parts) != 2 {
		t.Fatalf("Expected 2 parts, got %d", len(parts))
	}
	if got := parts[0].Get("thoughtSignature").String(); got != signature.GeminiSkipThoughtSignatureValidator {
		t.Fatalf("first call signature = %q, want sentinel", got)
	}
	if parts[1].Get("thoughtSignature").Exists() {
		t.Fatalf("second parallel call should remain unsigned: %s", parts[1].Raw)
	}
}

func TestFixCLIToolResponse_PreservesFunctionResponseParts(t *testing.T) {
	// When functionResponse contains a "parts" field with inlineData (from Claude
	// translator's image embedding), fixCLIToolResponse should preserve it as-is.
	// parseFunctionResponseRaw returns response.Raw for valid JSON objects,
	// so extra fields like "parts" survive the pipeline.
	input := `{
		"model": "claude-opus-4-6-thinking",
		"request": {
			"contents": [
				{
					"role": "model",
					"parts": [
						{
							"functionCall": {"name": "screenshot", "args": {}}
						}
					]
				},
				{
					"role": "function",
					"parts": [
						{
							"functionResponse": {
								"id": "tool-001",
								"name": "screenshot",
								"response": {"result": "Screenshot taken"},
								"parts": [
									{"inlineData": {"mimeType": "image/png", "data": "iVBOR"}}
								]
							}
						}
					]
				}
			]
		}
	}`

	result, err := fixCLIToolResponse([]byte(input))
	if err != nil {
		t.Fatalf("fixCLIToolResponse failed: %v", err)
	}

	// Find the function response content (role=function)
	contents := ojson.GetBytesNoCopy(result, "request.contents").Array()
	var funcContent ojson.Result
	for _, c := range contents {
		if c.Get("role").String() == "function" {
			funcContent = c
			break
		}
	}
	if !funcContent.Exists() {
		t.Fatal("function role content should exist in output")
	}

	// The functionResponse should be preserved with its parts field
	funcResp := funcContent.Get("parts.0.functionResponse")
	if !funcResp.Exists() {
		t.Fatal("functionResponse should exist in output")
	}

	// Verify the parts field with inlineData is preserved
	inlineParts := funcResp.Get("parts").Array()
	if len(inlineParts) != 1 {
		t.Fatalf("Expected 1 inlineData part in functionResponse.parts, got %d", len(inlineParts))
	}
	if inlineParts[0].Get("inlineData.mimeType").String() != "image/png" {
		t.Errorf("Expected mimeType 'image/png', got '%s'", inlineParts[0].Get("inlineData.mimeType").String())
	}
	if inlineParts[0].Get("inlineData.data").String() != "iVBOR" {
		t.Errorf("Expected data 'iVBOR', got '%s'", inlineParts[0].Get("inlineData.data").String())
	}

	// Verify the input response.result field is preserved by the grouping helper.
	if funcResp.Get("response.result").String() != "Screenshot taken" {
		t.Errorf("Expected response.result 'Screenshot taken', got '%s'", funcResp.Get("response.result").String())
	}
}

func TestFixCLIToolResponse_BackfillsEmptyFunctionResponseName(t *testing.T) {
	// Empty functionResponse names are backfilled from the corresponding functionCall.
	input := `{
		"model": "gemini-3-pro-preview",
		"request": {
			"contents": [
				{
					"role": "model",
					"parts": [
						{"functionCall": {"name": "Bash", "args": {"cmd": "ls"}}}
					]
				},
				{
					"role": "function",
					"parts": [
						{"functionResponse": {"name": "", "response": {"output": "file1.txt"}}}
					]
				}
			]
		}
	}`

	result, err := fixCLIToolResponse([]byte(input))
	if err != nil {
		t.Fatalf("fixCLIToolResponse failed: %v", err)
	}

	contents := ojson.GetBytesNoCopy(result, "request.contents").Array()
	var funcContent ojson.Result
	for _, c := range contents {
		if c.Get("role").String() == "function" {
			funcContent = c
			break
		}
	}
	if !funcContent.Exists() {
		t.Fatal("function role content should exist in output")
	}

	name := funcContent.Get("parts.0.functionResponse.name").String()
	if name != "Bash" {
		t.Errorf("Expected backfilled name 'Bash', got '%s'", name)
	}
}

func TestFixCLIToolResponse_BackfillsMultipleEmptyNames(t *testing.T) {
	// Parallel function calls: both responses have empty names.
	input := `{
		"model": "gemini-3-pro-preview",
		"request": {
			"contents": [
				{
					"role": "model",
					"parts": [
						{"functionCall": {"name": "Read", "args": {"path": "/a"}}},
						{"functionCall": {"name": "Grep", "args": {"pattern": "x"}}}
					]
				},
				{
					"role": "function",
					"parts": [
						{"functionResponse": {"name": "", "response": {"result": "content a"}}},
						{"functionResponse": {"name": "", "response": {"result": "match x"}}}
					]
				}
			]
		}
	}`

	result, err := fixCLIToolResponse([]byte(input))
	if err != nil {
		t.Fatalf("fixCLIToolResponse failed: %v", err)
	}

	contents := ojson.GetBytesNoCopy(result, "request.contents").Array()
	var funcContent ojson.Result
	for _, c := range contents {
		if c.Get("role").String() == "function" {
			funcContent = c
			break
		}
	}
	if !funcContent.Exists() {
		t.Fatal("function role content should exist in output")
	}

	parts := funcContent.Get("parts").Array()
	if len(parts) != 2 {
		t.Fatalf("Expected 2 function response parts, got %d", len(parts))
	}

	name0 := parts[0].Get("functionResponse.name").String()
	name1 := parts[1].Get("functionResponse.name").String()
	if name0 != "Read" {
		t.Errorf("Expected first response name 'Read', got '%s'", name0)
	}
	if name1 != "Grep" {
		t.Errorf("Expected second response name 'Grep', got '%s'", name1)
	}
}

func TestFixCLIToolResponse_PreservesExistingName(t *testing.T) {
	// When functionResponse already has a valid name, it should be preserved.
	input := `{
		"model": "gemini-3-pro-preview",
		"request": {
			"contents": [
				{
					"role": "model",
					"parts": [
						{"functionCall": {"name": "Bash", "args": {}}}
					]
				},
				{
					"role": "function",
					"parts": [
						{"functionResponse": {"name": "Bash", "response": {"result": "ok"}}}
					]
				}
			]
		}
	}`

	result, err := fixCLIToolResponse([]byte(input))
	if err != nil {
		t.Fatalf("fixCLIToolResponse failed: %v", err)
	}

	contents := ojson.GetBytesNoCopy(result, "request.contents").Array()
	var funcContent ojson.Result
	for _, c := range contents {
		if c.Get("role").String() == "function" {
			funcContent = c
			break
		}
	}
	if !funcContent.Exists() {
		t.Fatal("function role content should exist in output")
	}

	name := funcContent.Get("parts.0.functionResponse.name").String()
	if name != "Bash" {
		t.Errorf("Expected preserved name 'Bash', got '%s'", name)
	}
}

func TestFixCLIToolResponse_MoreResponsesThanCalls(t *testing.T) {
	// If there are more function responses than calls, unmatched extras are discarded by grouping.
	input := `{
		"model": "gemini-3-pro-preview",
		"request": {
			"contents": [
				{
					"role": "model",
					"parts": [
						{"functionCall": {"name": "Bash", "args": {}}}
					]
				},
				{
					"role": "function",
					"parts": [
						{"functionResponse": {"name": "", "response": {"result": "ok"}}},
						{"functionResponse": {"name": "", "response": {"result": "extra"}}}
					]
				}
			]
		}
	}`

	result, err := fixCLIToolResponse([]byte(input))
	if err != nil {
		t.Fatalf("fixCLIToolResponse failed: %v", err)
	}

	contents := ojson.GetBytesNoCopy(result, "request.contents").Array()
	var funcContent ojson.Result
	for _, c := range contents {
		if c.Get("role").String() == "function" {
			funcContent = c
			break
		}
	}
	if !funcContent.Exists() {
		t.Fatal("function role content should exist in output")
	}

	// First response should be backfilled from the call
	name0 := funcContent.Get("parts.0.functionResponse.name").String()
	if name0 != "Bash" {
		t.Errorf("Expected first response name 'Bash', got '%s'", name0)
	}
}

func TestFixCLIToolResponse_MoreResponsesThanCallsDoesNotCorruptNextTurn(t *testing.T) {
	input := `{
		"model": "gemini-3.8-flash",
		"request": {
			"contents": [
				{
					"role": "user",
					"parts": [{"text": "Inspect the project structure"}]
				},
				{
					"role": "model",
					"parts": [
						{"functionCall": {"id": "call_210083", "name": "glob", "args": {"pattern": "src/**"}}},
						{"functionCall": {"id": "call_210092", "name": "grep_search", "args": {"query": "header"}}},
						{"functionCall": {"id": "call_210101", "name": "web_fetch", "args": {"url": "https://example.com"}}}
					]
				},
				{
					"role": "user",
					"parts": [
						{"functionResponse": {"id": "call_210083", "name": "glob", "response": {"output": "a"}}},
						{"functionResponse": {"id": "call_210092", "name": "grep_search", "response": {"output": "b"}}},
						{"functionResponse": {"id": "call_210101", "name": "web_fetch", "response": {"output": "c"}}},
						{"functionResponse": {"id": "call_203720", "name": "glob", "response": {"output": "orphan"}}}
					]
				},
				{
					"role": "model",
					"parts": [
						{"functionCall": {"id": "call_153280", "name": "glob", "args": {"pattern": "src/components/**"}}},
						{"functionCall": {"id": "call_153283", "name": "glob", "args": {"pattern": "src/i18n/**"}}}
					]
				},
				{
					"role": "user",
					"parts": [
						{"functionResponse": {"id": "call_153280", "name": "glob", "response": {"output": "d"}}},
						{"functionResponse": {"id": "call_153283", "name": "glob", "response": {"output": "e"}}}
					]
				}
			]
		}
	}`

	result, err := fixCLIToolResponse([]byte(input))
	if err != nil {
		t.Fatalf("fixCLIToolResponse failed: %v", err)
	}

	if errValidate := signature.ValidateGeminiFunctionCallPairing(result); errValidate != nil {
		t.Fatalf("expected valid function call pairing after fixCLIToolResponse, got error: %v\noutput: %s", errValidate, result)
	}

	gotID0 := ojson.GetBytesNoCopy(result, "request.contents.4.parts.0.functionResponse.id").String()
	gotID1 := ojson.GetBytesNoCopy(result, "request.contents.4.parts.1.functionResponse.id").String()
	if gotID0 != "call_153280" || gotID1 != "call_153283" {
		t.Fatalf("contents[4] response IDs = [%q, %q], want [call_153280, call_153283]", gotID0, gotID1)
	}
}

func TestFixCLIToolResponse_MultipleGroupsFIFO(t *testing.T) {
	// Two sequential function call groups should be matched FIFO.
	input := `{
		"model": "gemini-3-pro-preview",
		"request": {
			"contents": [
				{
					"role": "model",
					"parts": [
						{"functionCall": {"name": "Read", "args": {}}}
					]
				},
				{
					"role": "function",
					"parts": [
						{"functionResponse": {"name": "", "response": {"result": "file content"}}}
					]
				},
				{
					"role": "model",
					"parts": [
						{"functionCall": {"name": "Grep", "args": {}}}
					]
				},
				{
					"role": "function",
					"parts": [
						{"functionResponse": {"name": "", "response": {"result": "match"}}}
					]
				}
			]
		}
	}`

	result, err := fixCLIToolResponse([]byte(input))
	if err != nil {
		t.Fatalf("fixCLIToolResponse failed: %v", err)
	}

	contents := ojson.GetBytesNoCopy(result, "request.contents").Array()
	var funcContents []ojson.Result
	for _, c := range contents {
		if c.Get("role").String() == "function" {
			funcContents = append(funcContents, c)
		}
	}
	if len(funcContents) != 2 {
		t.Fatalf("Expected 2 function contents, got %d", len(funcContents))
	}

	name0 := funcContents[0].Get("parts.0.functionResponse.name").String()
	name1 := funcContents[1].Get("parts.0.functionResponse.name").String()
	if name0 != "Read" {
		t.Errorf("Expected first group name 'Read', got '%s'", name0)
	}
	if name1 != "Grep" {
		t.Errorf("Expected second group name 'Grep', got '%s'", name1)
	}
}

func TestConvertGeminiRequestToAntigravityDeduplicatesRequestWideAndDisambiguatesTools(t *testing.T) {
	first := "mcp__plugin_cloudflare_cloudflare-builds__workers_builds_get_build"
	second := "mcp__plugin_cloudflare_cloudflare-builds__workers_builds_get_build_logs"
	inputJSON := []byte(`{
		"contents":[
			{"role":"model","parts":[{"functionCall":{"name":"` + second + `","args":{}}}]},
			{"role":"user","parts":[{"functionResponse":{"name":"` + second + `","response":{}}}]}
		],
		"tools":[
			{"functionDeclarations":[
				{"name":"lookup","parameters":{"type":"object"}},
				{"name":"` + first + `","parameters":{"type":"object"}}
			]},
			{"function_declarations":[
				{"name":"lookup","parameters":{"type":"object"}},
				{"name":"` + second + `","parameters":{"type":"object"}}
			]},
			{"functionDeclarations":[{"name":"lookup","parameters":{"type":"object"}}]}
		],
		"toolConfig":{"functionCallingConfig":{"mode":"ANY","allowedFunctionNames":["` + second + `"]}}
	}`)

	out, _ := ConvertGeminiRequestToAntigravity("gemini-3-flash", inputJSON, false)
	if got := len(ojson.GetBytesNoCopy(out, "request.tools").Array()); got != 2 {
		t.Fatalf("tool count = %d, want 2 after removing the empty duplicate node. Output: %s", got, out)
	}
	camel := ojson.GetBytesNoCopy(out, "request.tools.0.functionDeclarations").Array()
	snake := ojson.GetBytesNoCopy(out, "request.tools.1.function_declarations").Array()
	if len(camel)+len(snake) != 3 {
		t.Fatalf("declaration count = %d, want 3. Output: %s", len(camel)+len(snake), out)
	}
	if len(camel) != 2 || len(snake) != 1 {
		t.Fatalf("declaration distribution = %d/%d, want 2/1. Output: %s", len(camel), len(snake), out)
	}
	firstMapped := camel[1].Get("name").String()
	secondMapped := snake[0].Get("name").String()
	if firstMapped == secondMapped || len(secondMapped) > 64 {
		t.Fatalf("collision names = %q and %q, want distinct names <= 64 chars", firstMapped, secondMapped)
	}
	if !camel[0].Get("parametersJsonSchema").Exists() || !snake[0].Get("parametersJsonSchema").Exists() {
		t.Fatalf("parameters were not normalized. Output: %s", out)
	}
	if got := ojson.GetBytesNoCopy(out, "request.contents.0.parts.0.functionCall.name").String(); got != secondMapped {
		t.Fatalf("functionCall.name = %q, want %q. Output: %s", got, secondMapped, out)
	}
	if got := ojson.GetBytesNoCopy(out, "request.contents.1.parts.0.functionResponse.name").String(); got != secondMapped {
		t.Fatalf("functionResponse.name = %q, want %q. Output: %s", got, secondMapped, out)
	}
	if got := ojson.GetBytesNoCopy(out, "request.toolConfig.functionCallingConfig.allowedFunctionNames.0").String(); got != secondMapped {
		t.Fatalf("allowedFunctionNames.0 = %q, want %q. Output: %s", got, secondMapped, out)
	}
}

func TestConvertGeminiRequestToAntigravityMapsSnakeCaseFunctionReferences(t *testing.T) {
	inputJSON := []byte(`{
		"contents":[
			{"role":"model","parts":[{"function_call":{"name":"read_file","args":{}}}]},
			{"role":"user","parts":[{"function_response":{"name":"read_file","response":{}}}]}
		],
		"tools":[{"function_declarations":[{"name":"read/file"},{"name":"read_file"}]}],
		"tool_config":{"function_calling_config":{"allowed_function_names":["read_file"]}}
	}`)

	out, _ := ConvertGeminiRequestToAntigravity("gemini-3-flash", inputJSON, false)
	mapped := ojson.GetBytesNoCopy(out, "request.tools.0.function_declarations.1.name").String()
	if mapped == "" {
		t.Fatalf("mapped declaration name is empty. Output: %s", out)
	}
	for _, path := range []string{
		"request.contents.0.parts.0.function_call.name",
		"request.contents.1.parts.0.function_response.name",
		"request.tool_config.function_calling_config.allowed_function_names.0",
	} {
		if got := ojson.GetBytesNoCopy(out, path).String(); got != mapped {
			t.Fatalf("%s = %q, want %q. Output: %s", path, got, mapped, out)
		}
	}
}

func TestSanitizeAntigravityClaudeGeminiRequestSignatures_PreservesNumberPrecision(t *testing.T) {
	inputJSON := []byte(`{
		"project": "",
		"model": "claude-sonnet-4-6",
		"request": {
			"contents": [
				{
					"role": "model",
					"parts": [
						{
							"text": "thinking",
							"thought": true,
							"thoughtSignature": "invalid"
						},
						{
							"functionCall": {
								"name": "calc",
								"args": {
									"n": 12345678901234567890,
									"big": 9007199254740993
								}
							}
						}
					]
				}
			]
		}
	}`)

	output := SanitizeAntigravityClaudeGeminiRequestSignatures("claude-sonnet-4-6", inputJSON)
	outputStr := string(output)

	bigVal := ojson.Get(outputStr, "request.contents.0.parts.0.functionCall.args.big").Raw
	nVal := ojson.Get(outputStr, "request.contents.0.parts.0.functionCall.args.n").Raw

	if bigVal != "9007199254740993" {
		t.Errorf("Precision lost for big: got %s, want 9007199254740993", bigVal)
	}
	if nVal != "12345678901234567890" {
		t.Errorf("Precision lost for n: got %s, want 12345678901234567890", nVal)
	}
}

func TestSanitizeAntigravityClaudeGeminiRequestSignatures_StripsFunctionCallSignatureForClaudeModel(t *testing.T) {
	inputJSON := []byte(`{
		"project": "",
		"model": "claude-sonnet-4-6",
		"request": {
			"contents": [
				{
					"role": "model",
					"parts": [
						{
							"functionCall": {
								"name": "calc",
								"args": {}
							},
							"thoughtSignature": "skip_thought_signature_validator"
						}
					]
				}
			]
		}
	}`)

	output := SanitizeAntigravityClaudeGeminiRequestSignatures("claude-sonnet-4-6", inputJSON)
	outputStr := string(output)

	sig := ojson.Get(outputStr, "request.contents.0.parts.0.thoughtSignature")
	if sig.Exists() {
		t.Fatalf("expected functionCall thoughtSignature to be stripped for Claude target model, got %s", sig.Raw)
	}
}

func TestSanitizeAntigravityClaudeGeminiRequestSignatures_StrictTypeChecks(t *testing.T) {
	// Non-boolean thought (e.g. "true" as string) and non-string text (e.g. 123) should not be treated as valid thinking block
	inputJSON := []byte(`{
		"project": "",
		"model": "claude-sonnet-4-6",
		"request": {
			"contents": [
				{
					"role": "model",
					"parts": [
						{
							"text": "reasoning",
							"thought": "true",
							"thoughtSignature": "valid_signature_1234567890123456789012345678901234567890"
						},
						{
							"text": 123,
							"thought": true,
							"thoughtSignature": "valid_signature_1234567890123456789012345678901234567890"
						},
						{
							"text": "valid answer"
						}
					]
				}
			]
		}
	}`)

	output := SanitizeAntigravityClaudeGeminiRequestSignatures("claude-sonnet-4-6", inputJSON)
	outputStr := string(output)

	parts := ojson.Get(outputStr, "request.contents.0.parts").Array()
	for i, part := range parts {
		if sig := part.Get("thoughtSignature"); sig.Exists() {
			t.Fatalf("part %d should not retain thoughtSignature, got %s", i, sig.Raw)
		}
	}
}

func TestSanitizeAntigravityClaudeGeminiRequestSignatures_StripsDuplicateSignatureKeys(t *testing.T) {
	inputJSON := []byte(`{
		"project": "",
		"model": "claude-sonnet-4-6",
		"request": {
			"contents": [
				{
					"role": "model",
					"parts": [
						{
							"functionCall": {
								"name": "calc",
								"args": {}
							},
							"thoughtSignature": "first_signature",
							"thoughtSignature": "second_signature"
						},
						{
							"functionCall": {"name": "first"},
							"functionCall": {
								"name": "second",
								"thoughtSignature": "secret"
							}
						},
						{
							"functionCall": {
								"name": "first",
								"thoughtSignature": "secret"
							},
							"functionCall": {"name": "second"}
						},
						{
							"thoughtSignature": null,
							"thoughtSignature": "second_sig",
							"text": "regular answer"
						},
						{
							"thoughtSignature": "secret",
							"thoughtSignature": null,
							"text": "regular answer 2"
						},
						{
							"thoughtSignature": {"nested": "obj"},
							"text": "object sig"
						},
						{
							"thoughtSignature": [1, 2, 3],
							"text": "array sig"
						},
						{
							"functionCall": {"thought\u0053ignature": "secret"},
							"functionCall": {"name": "safe"}
						}
					]
				}
			]
		}
	}`)

	output := SanitizeAntigravityClaudeGeminiRequestSignatures("claude-sonnet-4-6", inputJSON)
	outputStr := string(output)

	for i := 0; i < 8; i++ {
		sig := ojson.Get(outputStr, fmt.Sprintf("request.contents.0.parts.%d.thoughtSignature", i))
		if sig.Exists() {
			t.Fatalf("part %d: expected all duplicate thoughtSignature fields to be stripped, got %s", i, sig.Raw)
		}
		fcSig := ojson.Get(outputStr, fmt.Sprintf("request.contents.0.parts.%d.functionCall.thoughtSignature", i))
		if fcSig.Exists() {
			t.Fatalf("part %d: expected functionCall thoughtSignature to be stripped, got %s", i, fcSig.Raw)
		}
	}
}

func TestSanitizeAntigravityClaudeGeminiRequestSignatures_StringValueNotTreatedAsKey(t *testing.T) {
	// A part where "thoughtSignature" is a tool name (string value), not a key, should not trigger signature sanitization
	inputJSON := []byte(`{
		"project": "",
		"model": "claude-sonnet-4-6",
		"request": {
			"contents": [
				{
					"role": "model",
					"parts": [
						{
							"functionCall": {
								"name": "thoughtSignature",
								"args": {
									"query": "thought_signature"
								}
							}
						}
					]
				}
			]
		}
	}`)

	output := SanitizeAntigravityClaudeGeminiRequestSignatures("claude-sonnet-4-6", inputJSON)
	// Output should preserve the exact input string because no signature keys exist
	if string(output) != string(inputJSON) {
		t.Fatalf("expected unchanged output for non-key values, got %s", string(output))
	}
}

func TestSanitizeAntigravityClaudeGeminiRequestSignatures_LargeNumberDoesNotHaltKeyScan(t *testing.T) {
	// A part with numbers outside float64 range should not break token scanning
	inputJSON := []byte(`{
		"project": "",
		"model": "claude-sonnet-4-6",
		"request": {
			"contents": [
				{
					"role": "model",
					"parts": [
						{
							"functionCall": {"args": {"n": 1e10000}},
							"functionCall": {"thoughtSignature": "secret"},
							"functionCall": {"name": "safe"}
						}
					]
				}
			]
		}
	}`)

	output := SanitizeAntigravityClaudeGeminiRequestSignatures("claude-sonnet-4-6", inputJSON)
	outputStr := string(output)

	fcSig := ojson.Get(outputStr, "request.contents.0.parts.0.functionCall.thoughtSignature")
	if fcSig.Exists() {
		t.Fatalf("expected hidden thoughtSignature to be stripped despite large number, got %s", fcSig.Raw)
	}
}

func TestFixCLIToolResponse_AttachesSiblingInlineDataToNearestFunctionResponse(t *testing.T) {
	tests := []struct {
		name  string
		parts string
		want  []struct {
			id   string
			mime string
			data string
		}
	}{
		{
			name: "snake_case sibling after single response",
			parts: `{"functionResponse":{"name":"read","response":{"result":"Read image file [image/png]"},"id":"call_1"}},` +
				`{"inline_data":{"mime_type":"image/png","data":"QUJD"}}`,
			want: []struct {
				id   string
				mime string
				data string
			}{{id: "call_1", mime: "image/png", data: "QUJD"}},
		},
		{
			name: "camelCase sibling after single response",
			parts: `{"functionResponse":{"name":"read","response":{"result":"ok"},"id":"call_1"}},` +
				`{"inlineData":{"mimeType":"image/webp","data":"NEW"}}`,
			want: []struct {
				id   string
				mime string
				data string
			}{{id: "call_1", mime: "image/webp", data: "NEW"}},
		},
		{
			name: "append sibling onto existing functionResponse.parts",
			parts: `{"functionResponse":{"name":"read","response":{"result":"ok"},"id":"call_1","parts":[{"inlineData":{"mimeType":"image/gif","data":"OLD"}}]}},` +
				`{"inlineData":{"mimeType":"image/webp","data":"NEW"}}`,
			want: []struct {
				id   string
				mime string
				data string
			}{
				{id: "call_1", mime: "image/gif", data: "OLD"},
			},
		},
		{
			name: "interleaved siblings attach to nearest response",
			parts: `{"functionResponse":{"name":"read","response":{"result":"A"},"id":"call_a"}},` +
				`{"inline_data":{"mime_type":"image/png","data":"AAA"}},` +
				`{"functionResponse":{"name":"read","response":{"result":"B"},"id":"call_b"}},` +
				`{"inline_data":{"mime_type":"image/jpeg","data":"BBB"}}`,
			want: []struct {
				id   string
				mime string
				data string
			}{
				{id: "call_a", mime: "image/png", data: "AAA"},
				{id: "call_b", mime: "image/jpeg", data: "BBB"},
			},
		},
		{
			name: "leading sibling attaches to first response",
			parts: `{"inline_data":{"mime_type":"image/png","data":"LEAD"}},` +
				`{"functionResponse":{"name":"read","response":{"result":"A"},"id":"call_a"}},` +
				`{"functionResponse":{"name":"read","response":{"result":"B"},"id":"call_b"}}`,
			want: []struct {
				id   string
				mime string
				data string
			}{
				{id: "call_a", mime: "image/png", data: "LEAD"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			modelParts := `{"functionCall":{"name":"read","id":"call_1"}}`
			if tt.name == "interleaved siblings attach to nearest response" || tt.name == "leading sibling attaches to first response" {
				modelParts = `{"functionCall":{"name":"read","id":"call_a"}},{"functionCall":{"name":"read","id":"call_b"}}`
			}
			input := `{"request":{"contents":[` +
				`{"role":"model","parts":[` + modelParts + `]},` +
				`{"role":"user","parts":[` + tt.parts + `]}` +
				`]}}`
			result, err := fixCLIToolResponse([]byte(input))
			if err != nil {
				t.Fatalf("fixCLIToolResponse failed: %v", err)
			}
			contents := ojson.GetBytesNoCopy(result, "request.contents").Array()
			if len(contents) != 2 {
				t.Fatalf("contents = %d, want 2. Output: %s", len(contents), result)
			}
			funcParts := contents[1].Get("parts").Array()
			gotByID := map[string][]ojson.Result{}
			for _, part := range funcParts {
				fr := part.Get("functionResponse")
				gotByID[fr.Get("id").String()] = fr.Get("parts").Array()
			}
			for _, want := range tt.want {
				images := gotByID[want.id]
				found := false
				for _, img := range images {
					if img.Get("inlineData.data").String() == want.data && img.Get("inlineData.mimeType").String() == want.mime {
						found = true
						break
					}
				}
				if !found {
					t.Fatalf("id=%s missing inlineData mime=%s data=%s. Output: %s", want.id, want.mime, want.data, result)
				}
			}
			if tt.name == "interleaved siblings attach to nearest response" {
				if len(gotByID["call_a"]) != 1 || len(gotByID["call_b"]) != 1 {
					t.Fatalf("nearest attribution failed: A=%d B=%d. Output: %s", len(gotByID["call_a"]), len(gotByID["call_b"]), result)
				}
			}
			if tt.name == "leading sibling attaches to first response" {
				if len(gotByID["call_b"]) != 0 {
					t.Fatalf("leading image leaked onto call_b. Output: %s", result)
				}
			}
			if tt.name == "append sibling onto existing functionResponse.parts" {
				images := gotByID["call_1"]
				if len(images) != 2 {
					t.Fatalf("existing+sibling parts = %d, want 2. Output: %s", len(images), result)
				}
				if images[1].Get("inlineData.data").String() != "NEW" {
					t.Fatalf("appended sibling data = %q, want NEW. Output: %s", images[1].Get("inlineData.data").String(), result)
				}
			}
		})
	}
}

func TestConvertGeminiRequestToAntigravity_PreservesUserPartsInToolResponseTurn(t *testing.T) {
	input := []byte(`{
		"contents": [
			{"role":"user","parts":[{"text":"call tool"}]},
			{"role":"model","parts":[{"functionCall":{"name":"foo","args":{},"id":"call_1"}}]},
			{"role":"user","parts":[
				{"text":"Please analyze this carefully:"},
				{"functionResponse":{"name":"foo","response":{"result":"bar"},"id":"call_1"}}
			]}
		]
	}`)

	out, errConvert := ConvertGeminiRequestToAntigravity("gemini-3-flash", input, false)
	if errConvert != nil {
		t.Fatalf("ConvertGeminiRequestToAntigravity failed: %v", errConvert)
	}
	contents := ojson.GetBytesNoCopy(out, "request.contents").Array()
	if len(contents) != 4 {
		t.Fatalf("contents = %d, want 4. Output: %s", len(contents), out)
	}
	if !contents[2].Get("parts.0.functionResponse").Exists() {
		t.Fatalf("function response should immediately follow model call. Output: %s", out)
	}
	if got := contents[3].Get("parts.0.text").String(); got != "Please analyze this carefully:" {
		t.Fatalf("preserved user text = %q, want %q. Output: %s", got, "Please analyze this carefully:", out)
	}
}

func TestConvertGeminiRequestToAntigravity_PreservesTextAfterGroupedToolResponses(t *testing.T) {
	input := []byte(`{
		"contents": [
			{"role":"user","parts":[{"text":"call tools"}]},
			{"role":"model","parts":[
				{"functionCall":{"name":"one","args":{},"id":"call_1"}},
				{"functionCall":{"name":"two","args":{},"id":"call_2"}}
			]},
			{"role":"user","parts":[
				{"functionResponse":{"name":"one","response":{"result":"first"},"id":"call_1"}},
				{"text":"remember this instruction"}
			]},
			{"role":"user","parts":[
				{"functionResponse":{"name":"two","response":{"result":"second"},"id":"call_2"}}
			]}
		]
	}`)

	out, errConvert := ConvertGeminiRequestToAntigravity("gemini-3-flash", input, false)
	if errConvert != nil {
		t.Fatalf("ConvertGeminiRequestToAntigravity failed: %v", errConvert)
	}
	contents := ojson.GetBytesNoCopy(out, "request.contents").Array()
	if len(contents) != 4 {
		t.Fatalf("contents = %d, want 4. Output: %s", len(contents), out)
	}
	responseParts := contents[2].Get("parts").Array()
	if len(responseParts) != 2 || !responseParts[0].Get("functionResponse").Exists() || !responseParts[1].Get("functionResponse").Exists() {
		t.Fatalf("grouped function responses should immediately follow model call. Output: %s", out)
	}
	if got := contents[3].Get("parts.0.text").String(); got != "remember this instruction" {
		t.Fatalf("deferred user text = %q, want %q. Output: %s", got, "remember this instruction", out)
	}
}

func TestConvertGeminiRequestToAntigravity_NormalizesPreservedToolResponseUserRole(t *testing.T) {
	for _, roleField := range []string{``, `,"role":"function"`} {
		input := []byte(`{"contents":[
			{"role":"model","parts":[{"functionCall":{"name":"foo","id":"call_1"}}]},
			{"parts":[
				{"text":"keep user role"},
				{"functionResponse":{"name":"foo","response":{"result":"bar"},"id":"call_1"}}
			]` + roleField + `}
		]}`)

		out, errConvert := ConvertGeminiRequestToAntigravity("gemini-3-flash", input, false)
		if errConvert != nil {
			t.Fatalf("ConvertGeminiRequestToAntigravity failed for role %q: %v", roleField, errConvert)
		}
		contents := ojson.GetBytesNoCopy(out, "request.contents").Array()
		if len(contents) != 3 {
			t.Fatalf("contents = %d, want 3 for role %q. Output: %s", len(contents), roleField, out)
		}
		if got := contents[2].Get("role").String(); got != "user" {
			t.Fatalf("preserved text role = %q, want user for role %q. Output: %s", got, roleField, out)
		}
	}
}

func TestConvertGeminiRequestToAntigravity_PreservesInterveningUserOrder(t *testing.T) {
	input := []byte(`{"contents":[
		{"role":"user","parts":[{"text":"call tools"}]},
		{"role":"model","parts":[
			{"functionCall":{"name":"one","id":"call_1"}},
			{"functionCall":{"name":"two","id":"call_2"}}
		]},
		{"role":"user","parts":[
			{"functionResponse":{"name":"one","response":{"result":"first"},"id":"call_1"}},
			{"text":"instruction one"}
		]},
		{"role":"user","parts":[{"text":"instruction two"}]},
		{"role":"user","parts":[
			{"functionResponse":{"name":"two","response":{"result":"second"},"id":"call_2"}}
		]}
	]}`)

	out, errConvert := ConvertGeminiRequestToAntigravity("gemini-3-flash", input, false)
	if errConvert != nil {
		t.Fatalf("ConvertGeminiRequestToAntigravity failed: %v", errConvert)
	}
	contents := ojson.GetBytesNoCopy(out, "request.contents").Array()
	if len(contents) != 5 {
		t.Fatalf("contents = %d, want 5. Output: %s", len(contents), out)
	}
	if contents[2].Get("parts.#").Int() != 2 || !contents[2].Get("parts.0.functionResponse").Exists() || !contents[2].Get("parts.1.functionResponse").Exists() {
		t.Fatalf("grouped responses should remain before deferred user turns. Output: %s", out)
	}
	if got := contents[3].Get("parts.0.text").String(); got != "instruction one" {
		t.Fatalf("first deferred user text = %q, want %q. Output: %s", got, "instruction one", out)
	}
	if got := contents[4].Get("parts.0.text").String(); got != "instruction two" {
		t.Fatalf("second deferred user text = %q, want %q. Output: %s", got, "instruction two", out)
	}
}

func TestFixCLIToolResponse_PreservesUserPartsWhenToolResponseGroupIsIncomplete(t *testing.T) {
	input := []byte(`{"request":{"contents":[
		{"role":"model","parts":[
			{"functionCall":{"name":"one","id":"call_1"}},
			{"functionCall":{"name":"two","id":"call_2"}}
		]},
		{"role":"user","parts":[
			{"functionResponse":{"name":"one","response":{"result":"first"},"id":"call_1"}},
			{"text":"keep this even if a response is missing"}
		]}
	]}}`)

	out, errFix := fixCLIToolResponse(input)
	if errFix != nil {
		t.Fatalf("fixCLIToolResponse failed: %v", errFix)
	}
	contents := ojson.GetBytesNoCopy(out, "request.contents").Array()
	if len(contents) != 2 {
		t.Fatalf("contents = %d, want 2. Output: %s", len(contents), out)
	}
	if got := contents[1].Get("parts.0.text").String(); got != "keep this even if a response is missing" {
		t.Fatalf("preserved user text = %q, want %q. Output: %s", got, "keep this even if a response is missing", out)
	}
}

func TestConvertGeminiRequestToAntigravity_PreservesSiblingToolImageOnUserRole(t *testing.T) {
	input := []byte(`{
		"contents": [
			{"role":"user","parts":[{"text":"read file"}]},
			{"role":"model","parts":[{"functionCall":{"name":"read","args":{},"id":"call_1"}}]},
			{"role":"user","parts":[
				{"functionResponse":{"name":"read","response":{"result":"Read image file [image/png]"},"id":"call_1"}},
				{"inline_data":{"mime_type":"image/png","data":"QUJD"}}
			]}
		]
	}`)
	out, _ := ConvertGeminiRequestToAntigravity("gemini-3-flash", input, false)
	contents := ojson.GetBytesNoCopy(out, "request.contents").Array()
	if len(contents) != 3 {
		t.Fatalf("contents = %d, want 3. Output: %s", len(contents), out)
	}
	funcContent := contents[2]
	if got := funcContent.Get("role").String(); got != "user" {
		t.Fatalf("role = %q, want user after Antigravity normalization. Output: %s", got, out)
	}
	funcResp := funcContent.Get("parts.0.functionResponse")
	if !funcResp.Exists() {
		t.Fatalf("functionResponse missing. Output: %s", out)
	}
	if got := funcResp.Get("id").String(); got != "call_1" {
		t.Fatalf("id = %q, want call_1", got)
	}
	if got := funcResp.Get("response.output").String(); got != "Read image file [image/png]" {
		t.Fatalf("result = %q", got)
	}
	inlineData := funcResp.Get("parts.0.inlineData")
	if !inlineData.Exists() {
		t.Fatalf("functionResponse.parts.0.inlineData missing. Output: %s", out)
	}
	if got := inlineData.Get("mimeType").String(); got != "image/png" {
		t.Fatalf("mimeType = %q, want image/png", got)
	}
	if got := inlineData.Get("data").String(); got != "QUJD" {
		t.Fatalf("data = %q, want QUJD", got)
	}
	if funcContent.Get("parts.1.inline_data").Exists() || funcContent.Get("parts.1.inlineData").Exists() {
		t.Fatalf("sibling inline data should be absorbed into functionResponse.parts. Output: %s", out)
	}
}

func TestNormalizeRoles_InvalidRoleWithoutFunctionResponseAlternates(t *testing.T) {
	inputJSON := []byte(`{
		"contents": [
			{"role": "user", "parts": [{"text": "first"}]},
			{"role": "invalid", "parts": [{"text": "second"}]}
		]
	}`)
	out, _ := ConvertGeminiRequestToAntigravity("gemini-3-flash", inputJSON, false)
	contents := ojson.GetBytesNoCopy(out, "request.contents").Array()
	if len(contents) != 2 {
		t.Fatalf("expected 2 contents, got %d", len(contents))
	}
	if got := contents[1].Get("role").String(); got != "model" {
		t.Fatalf("text-only invalid role following user should normalize to model, got %q", got)
	}
}

func TestNormalizeRoles_InvalidRoleWithFunctionResponseNormalizesToUser(t *testing.T) {
	inputJSON := []byte(`{
		"contents": [
			{"role": "model", "parts": [{"functionCall": {"name": "test", "args": {}}}]},
			{"role": "user", "parts": [{"text": "intervening user message"}]},
			{"role": "invalid", "parts": [{"functionResponse": {"name": "test", "response": {}}}]}
		]
	}`)
	out, _ := ConvertGeminiRequestToAntigravity("gemini-3-flash", inputJSON, false)
	// Role functionResponse should NEVER be normalized to model
	for _, content := range ojson.GetBytesNoCopy(out, "request.contents").Array() {
		if content.Get("parts.0.functionResponse").Exists() {
			if got := content.Get("role").String(); got != "user" && got != "function" {
				t.Fatalf("functionResponse role should be user or function, got %q", got)
			}
		}
	}
}

func TestConvertGeminiRequestToAntigravity_TranslatesResponseJsonSchemaToResponseSchema(t *testing.T) {
	tests := []struct {
		name      string
		inputJSON string
	}{
		{
			name: "camelCase responseJsonSchema",
			inputJSON: `{
				"contents": [{"role": "user", "parts": [{"text": "hello"}]}],
				"generationConfig": {
					"responseMimeType": "application/json",
					"responseJsonSchema": {
						"type": "OBJECT",
						"properties": {"message": {"type": "STRING"}},
						"required": ["message"]
					}
				}
			}`,
		},
		{
			name: "snake_case response_json_schema",
			inputJSON: `{
				"contents": [{"role": "user", "parts": [{"text": "hello"}]}],
				"generationConfig": {
					"responseMimeType": "application/json",
					"response_json_schema": {
						"type": "OBJECT",
						"properties": {"message": {"type": "STRING"}},
						"required": ["message"]
					}
				}
			}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, _ := ConvertGeminiRequestToAntigravity("gemini-3-flash", []byte(tt.inputJSON), false)

			schema := ojson.GetBytesNoCopy(out, "request.generationConfig.responseSchema")
			if !schema.Exists() {
				t.Fatalf("request.generationConfig.responseSchema missing. Output: %s", out)
			}
			if got := schema.Get("properties.message.type").String(); got != "STRING" {
				t.Fatalf("responseSchema.properties.message.type = %q, want STRING. Output: %s", got, out)
			}
			if ojson.GetBytesNoCopy(out, "request.generationConfig.responseJsonSchema").Exists() {
				t.Fatalf("request.generationConfig.responseJsonSchema should have been removed. Output: %s", out)
			}
			if ojson.GetBytesNoCopy(out, "request.generationConfig.response_json_schema").Exists() {
				t.Fatalf("request.generationConfig.response_json_schema should have been removed. Output: %s", out)
			}
		})
	}
}

func TestConvertGeminiRequestToAntigravity_PreservesExistingResponseSchema(t *testing.T) {
	inputJSON := []byte(`{
		"contents": [{"role": "user", "parts": [{"text": "hello"}]}],
		"generationConfig": {
			"responseMimeType": "application/json",
			"responseSchema": {
				"type": "OBJECT",
				"properties": {"name": {"type": "STRING"}},
				"required": ["name"]
			},
			"responseJsonSchema": {
				"type": "OBJECT",
				"properties": {"stale": {"type": "STRING"}}
			}
		}
	}`)
	out, _ := ConvertGeminiRequestToAntigravity("gemini-3-flash", inputJSON, false)

	schema := ojson.GetBytesNoCopy(out, "request.generationConfig.responseSchema")
	if !schema.Exists() {
		t.Fatalf("request.generationConfig.responseSchema missing. Output: %s", out)
	}
	if got := schema.Get("properties.name.type").String(); got != "STRING" {
		t.Fatalf("responseSchema.properties.name.type = %q, want STRING. Output: %s", got, out)
	}
	if schema.Get("properties.stale").Exists() {
		t.Fatalf("stale properties survived. Output: %s", out)
	}
	if ojson.GetBytesNoCopy(out, "request.generationConfig.responseJsonSchema").Exists() {
		t.Fatalf("request.generationConfig.responseJsonSchema should have been removed. Output: %s", out)
	}
}

func TestConvertGeminiRequestToAntigravity_PreservesExistingSnakeCaseResponseSchema(t *testing.T) {
	tests := []struct {
		name      string
		container string
		inputJSON string
	}{
		{
			name:      "generationConfig with response_schema and response_json_schema",
			container: "generationConfig",
			inputJSON: `{
				"contents": [{"role": "user", "parts": [{"text": "hello"}]}],
				"generationConfig": {
					"response_mime_type": "application/json",
					"response_schema": {
						"type": "OBJECT",
						"properties": {"name": {"type": "STRING"}}
					},
					"response_json_schema": {
						"type": "OBJECT",
						"properties": {"stale": {"type": "STRING"}}
					}
				}
			}`,
		},
		{
			name:      "generationConfig with response_schema and responseJsonSchema",
			container: "generationConfig",
			inputJSON: `{
				"contents": [{"role": "user", "parts": [{"text": "hello"}]}],
				"generationConfig": {
					"responseMimeType": "application/json",
					"response_schema": {
						"type": "OBJECT",
						"properties": {"name": {"type": "STRING"}}
					},
					"responseJsonSchema": {
						"type": "OBJECT",
						"properties": {"stale": {"type": "STRING"}}
					}
				}
			}`,
		},
		{
			name:      "generation_config with response_schema and response_json_schema",
			container: "generation_config",
			inputJSON: `{
				"contents": [{"role": "user", "parts": [{"text": "hello"}]}],
				"generation_config": {
					"response_mime_type": "application/json",
					"response_schema": {
						"type": "OBJECT",
						"properties": {"name": {"type": "STRING"}}
					},
					"response_json_schema": {
						"type": "OBJECT",
						"properties": {"stale": {"type": "STRING"}}
					}
				}
			}`,
		},
		{
			name:      "generation_config with response_schema and both responseJsonSchema variants",
			container: "generation_config",
			inputJSON: `{
				"contents": [{"role": "user", "parts": [{"text": "hello"}]}],
				"generation_config": {
					"response_mime_type": "application/json",
					"response_schema": {
						"type": "OBJECT",
						"properties": {"name": {"type": "STRING"}}
					},
					"responseJsonSchema": {
						"type": "OBJECT",
						"properties": {"staleCamel": {"type": "STRING"}}
					},
					"response_json_schema": {
						"type": "OBJECT",
						"properties": {"staleSnake": {"type": "STRING"}}
					}
				}
			}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := ConvertGeminiRequestToAntigravity("gemini-3-flash", []byte(tt.inputJSON), false)
			if err != nil {
				t.Fatalf("ConvertGeminiRequestToAntigravity returned error: %v", err)
			}

			basePath := "request." + tt.container
			snakeSchema := ojson.GetBytesNoCopy(out, basePath+".response_schema")
			if !snakeSchema.Exists() {
				t.Fatalf("%s.response_schema missing. Output: %s", basePath, out)
			}
			if got := snakeSchema.Get("properties.name.type").String(); got != "STRING" {
				t.Fatalf("%s.response_schema.properties.name.type = %q, want STRING. Output: %s", basePath, got, out)
			}
			if ojson.GetBytesNoCopy(out, basePath+".responseSchema").Exists() {
				t.Fatalf("duplicate %s.responseSchema should not be emitted alongside response_schema. Output: %s", basePath, out)
			}
			if ojson.GetBytesNoCopy(out, basePath+".responseJsonSchema").Exists() {
				t.Fatalf("%s.responseJsonSchema should have been removed. Output: %s", basePath, out)
			}
			if ojson.GetBytesNoCopy(out, basePath+".response_json_schema").Exists() {
				t.Fatalf("%s.response_json_schema should have been removed. Output: %s", basePath, out)
			}
		})
	}
}

func TestConvertGeminiRequestToAntigravity_RemovesEmptySystemInstructionParts(t *testing.T) {
	tests := []struct {
		name      string
		inputJSON string
		wantParts []string
		wantRole  string
	}{
		{
			name: "camelCase systemInstruction with single empty part removes systemInstruction",
			inputJSON: `{
				"contents": [{"role": "user", "parts": [{"text": "Hello"}]}],
				"systemInstruction": {"parts": [{}]},
				"generationConfig": {"temperature": 1}
			}`,
		},
		{
			name: "snake_case system_instruction with single empty part removes systemInstruction",
			inputJSON: `{
				"contents": [{"role": "user", "parts": [{"text": "Hello"}]}],
				"system_instruction": {"parts": [{}]},
				"generationConfig": {"temperature": 1}
			}`,
		},
		{
			name: "mixed empty and non-empty parts preserves valid parts and role",
			inputJSON: `{
				"contents": [{"role": "user", "parts": [{"text": "Hello"}]}],
				"systemInstruction": {
					"role": "user",
					"parts": [{}, {"text": "Be concise"}, {}]
				}
			}`,
			wantParts: []string{"Be concise"},
			wantRole:  "user",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := ConvertGeminiRequestToAntigravity("gemini-3.8-flash", []byte(tt.inputJSON), true)
			if err != nil {
				t.Fatalf("ConvertGeminiRequestToAntigravity returned error: %v", err)
			}
			if ojson.GetBytesNoCopy(out, "request.system_instruction").Exists() {
				t.Fatalf("request.system_instruction should not exist. Output: %s", out)
			}
			sys := ojson.GetBytesNoCopy(out, "request.systemInstruction")
			if len(tt.wantParts) == 0 {
				if sys.Exists() {
					t.Fatalf("request.systemInstruction should be removed when all parts are empty, got: %s", sys.Raw)
				}
				return
			}
			if !sys.Exists() {
				t.Fatalf("request.systemInstruction should exist. Output: %s", out)
			}
			if gotRole := sys.Get("role").String(); gotRole != tt.wantRole {
				t.Fatalf("request.systemInstruction.role = %q, want %q. Output: %s", gotRole, tt.wantRole, out)
			}
			parts := sys.Get("parts").Array()
			if len(parts) != len(tt.wantParts) {
				t.Fatalf("len(request.systemInstruction.parts) = %d, want %d. Output: %s", len(parts), len(tt.wantParts), out)
			}
			for i, wantText := range tt.wantParts {
				if gotText := parts[i].Get("text").String(); gotText != wantText {
					t.Fatalf("request.systemInstruction.parts[%d].text = %q, want %q. Output: %s", i, gotText, wantText, out)
				}
			}
		})
	}
}

func TestConvertGeminiRequestToAntigravity_NormalizesParametersNumericConstraints_Issue7149(t *testing.T) {
	inputJSON := []byte(`{
		"contents": [{"role": "user", "parts": [{"text": "hello"}]}],
		"tools": [{
			"functionDeclarations": [{
				"name": "run_command",
				"parameters": {
					"type": "OBJECT",
					"minProperties": "1",
					"maxProperties": "5",
					"properties": {
						"Message": {
							"type": "STRING",
							"minLength": "1",
							"maxLength": "100",
							"enum": ["1", "2"],
							"default": "1"
						},
						"Items": {
							"type": "ARRAY",
							"minItems": "1",
							"maxItems": "3",
							"items": {"type": "STRING", "minLength": "2"}
						}
					}
				}
			}]
		}]
	}`)

	out, err := ConvertGeminiRequestToAntigravity("gemini-3-flash", inputJSON, false)
	if err != nil {
		t.Fatalf("ConvertGeminiRequestToAntigravity returned error: %v", err)
	}

	schema := ojson.GetBytesNoCopy(out, "request.tools.0.functionDeclarations.0.parametersJsonSchema")
	if !schema.Exists() {
		t.Fatalf("expected parametersJsonSchema to exist, got: %s", out)
	}
	for _, tc := range []struct {
		path string
		want int64
	}{
		{"minProperties", 1},
		{"maxProperties", 5},
		{"properties.Message.minLength", 1},
		{"properties.Message.maxLength", 100},
		{"properties.Items.minItems", 1},
		{"properties.Items.maxItems", 3},
		{"properties.Items.items.minLength", 2},
	} {
		got := schema.Get(tc.path)
		if got.Type != ojson.Number || got.Int() != tc.want {
			t.Errorf("parametersJsonSchema.%s = %s (type %v), want number %d; schema=%s", tc.path, got.Raw, got.Type, tc.want, schema.Raw)
		}
	}
	if got := schema.Get("properties.Message.enum.0"); got.Type != ojson.String || got.String() != "1" {
		t.Errorf("enum.0 = %s (type %v), want string \"1\"", got.Raw, got.Type)
	}
	if got := schema.Get("properties.Message.default"); got.Type != ojson.String || got.String() != "1" {
		t.Errorf("default = %s (type %v), want string \"1\"", got.Raw, got.Type)
	}
}

func TestConvertGeminiRequestToAntigravity_NormalizesNumericProtoSchemaTypes_Issue8032(t *testing.T) {
	inputJSON := []byte(`{
		"contents": [{"role": "user", "parts": [{"text": "hello"}]}],
		"tools": [{
			"functionDeclarations": [{
				"name": "search",
				"parameters": {
					"type": 6,
					"properties": {
						"query": {"type": 1},
						"tags": {"type": 5, "items": {"type": 1}}
					}
				}
			}]
		}]
	}`)

	out, err := ConvertGeminiRequestToAntigravity("gemini-3-flash", inputJSON, false)
	if err != nil {
		t.Fatalf("ConvertGeminiRequestToAntigravity returned error: %v", err)
	}

	schema := ojson.GetBytesNoCopy(out, "request.tools.0.functionDeclarations.0.parametersJsonSchema")
	for _, tc := range []struct {
		path string
		want string
	}{
		{"type", "object"},
		{"properties.query.type", "string"},
		{"properties.tags.type", "array"},
		{"properties.tags.items.type", "string"},
	} {
		got := schema.Get(tc.path)
		if got.Type != ojson.String || got.String() != tc.want {
			t.Errorf("parametersJsonSchema.%s = %s (type %v), want string %q", tc.path, got.Raw, got.Type, tc.want)
		}
	}
}

func TestSanitizeAntigravityClaudeGeminiRequestSignatures_CanonicalizesUnchangedNonCanonicalThoughtSignature(t *testing.T) {
	nativeSig := testAntigravityGeminiClaudeSignature(t)
	canonicalSig, ok := signature.CompatibleAntigravityClaudeThinkingSignature(nativeSig)
	if !ok {
		t.Fatal("test Claude signature should be compatible with Antigravity Claude")
	}
	// Ensure the test input is already normalized so normalized == rawSignature.
	if reNormalized, reOK := signature.CompatibleAntigravityClaudeThinkingSignature(canonicalSig); !reOK || reNormalized != canonicalSig {
		t.Fatalf("expected canonicalSig to be idempotent, got (%q, %v)", reNormalized, reOK)
	}

	tests := []struct {
		name      string
		partJSON  string
		checkDrop string
	}{
		{
			name:      "snake_case thought_signature",
			partJSON:  `{"text":"reasoning","thought":true,"thought_signature":"` + canonicalSig + `"}`,
			checkDrop: "thought_signature",
		},
		{
			name:      "extra_content.google.thought_signature",
			partJSON:  `{"text":"reasoning","thought":true,"extra_content":{"google":{"thought_signature":"` + canonicalSig + `"}}}`,
			checkDrop: "extra_content.google.thought_signature",
		},
		{
			name:      "extra_content.google.thoughtSignature",
			partJSON:  `{"text":"reasoning","thought":true,"extra_content":{"google":{"thoughtSignature":"` + canonicalSig + `"}}}`,
			checkDrop: "extra_content.google.thoughtSignature",
		},
		{
			name:      "canonical thoughtSignature with extra thought_signature",
			partJSON:  `{"text":"reasoning","thought":true,"thoughtSignature":"` + canonicalSig + `","thought_signature":"stale"}`,
			checkDrop: "thought_signature",
		},
		{
			name:     "duplicate thoughtSignature keys with valid last value",
			partJSON: `{"text":"reasoning","thought":true,"thoughtSignature":"stale","thoughtSignature":"` + canonicalSig + `"}`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			inputJSON := []byte(`{"project":"","model":"claude-opus-4-6-thinking","request":{"contents":[{"role":"model","parts":[` + tc.partJSON + `]}]}}`)
			output := SanitizeAntigravityClaudeGeminiRequestSignatures("claude-opus-4-6-thinking", inputJSON)
			part := ojson.GetBytesNoCopy(output, "request.contents.0.parts.0")

			if got := part.Get("thoughtSignature").String(); got != canonicalSig {
				t.Fatalf("thoughtSignature = %q, want %q; output=%s", got, canonicalSig, output)
			}
			if tc.checkDrop != "" && part.Get(tc.checkDrop).Exists() {
				t.Fatalf("%s should be removed after canonicalization; output=%s", tc.checkDrop, output)
			}
			if count := strings.Count(part.Raw, `"thoughtSignature"`); count != 1 {
				t.Fatalf("expected exactly 1 thoughtSignature key, got %d; part=%s", count, part.Raw)
			}
		})
	}
}

func TestSanitizeAntigravityClaudeGeminiRequestSignatures_PrunesEmptyExtraContentShell(t *testing.T) {
	nativeSig := testAntigravityGeminiClaudeSignature(t)
	canonicalSig, ok := signature.CompatibleAntigravityClaudeThinkingSignature(nativeSig)
	if !ok {
		t.Fatal("test Claude signature should be compatible with Antigravity Claude")
	}

	t.Run("thinking_part_prunes_empty_extra_content_shell", func(t *testing.T) {
		inputJSON := []byte(`{"project":"","model":"claude-opus-4-6-thinking","request":{"contents":[{"role":"model","parts":[{"text":"reasoning","thought":true,"extra_content":{"google":{"thought_signature":"` + canonicalSig + `"}}}]}]}}`)
		output := SanitizeAntigravityClaudeGeminiRequestSignatures("claude-opus-4-6-thinking", inputJSON)
		part := ojson.GetBytesNoCopy(output, "request.contents.0.parts.0")

		if got := part.Get("thoughtSignature").String(); got != canonicalSig {
			t.Fatalf("thoughtSignature = %q, want %q; part=%s", got, canonicalSig, part.Raw)
		}
		if part.Get("extra_content").Exists() {
			t.Fatalf("empty extra_content shell should be pruned; part=%s", part.Raw)
		}
	})

	t.Run("dropped_signature_prunes_empty_extra_content_across_part_kinds", func(t *testing.T) {
		inputJSON := []byte(`{"project":"","model":"claude-opus-4-6-thinking","request":{"contents":[{"role":"user","parts":[{"text":"hi","extra_content":{"google":{"thought_signature":"` + canonicalSig + `"}}}]},{"role":"model","parts":[{"text":"answer","extra_content":{"google":{"thought_signature":"` + canonicalSig + `"}}}]},{"role":"user","parts":[{"functionResponse":{"name":"lookup","response":{"result":"ok"}},"extra_content":{"google":{"thought_signature":"` + canonicalSig + `"}}}]}]}}`)
		output := SanitizeAntigravityClaudeGeminiRequestSignatures("claude-opus-4-6-thinking", inputJSON)
		for contentIdx := 0; contentIdx < 3; contentIdx++ {
			part := ojson.GetBytesNoCopy(output, fmt.Sprintf("request.contents.%d.parts.0", contentIdx))
			if part.Get("extra_content").Exists() {
				t.Fatalf("content %d part 0 left empty extra_content shell: %s", contentIdx, part.Raw)
			}
		}
	})

	t.Run("preserves_non_empty_sibling_fields", func(t *testing.T) {
		inputJSON := []byte(`{"project":"","model":"claude-opus-4-6-thinking","request":{"contents":[{"role":"model","parts":[{"text":"r1","thought":true,"extra_content":{"google":{"thought_signature":"` + canonicalSig + `","other":"keep"}}},{"text":"r2","thought":true,"extra_content":{"google":{"thought_signature":"` + canonicalSig + `"},"sibling":"keep"}}]}]}}`)
		output := SanitizeAntigravityClaudeGeminiRequestSignatures("claude-opus-4-6-thinking", inputJSON)

		p0 := ojson.GetBytesNoCopy(output, "request.contents.0.parts.0")
		if p0.Get("extra_content.google.thought_signature").Exists() {
			t.Fatalf("p0 thought_signature should be removed; part=%s", p0.Raw)
		}
		if got := p0.Get("extra_content.google.other").String(); got != "keep" {
			t.Fatalf("p0 extra_content.google.other = %q, want keep; part=%s", got, p0.Raw)
		}

		p1 := ojson.GetBytesNoCopy(output, "request.contents.0.parts.1")
		if p1.Get("extra_content.google").Exists() {
			t.Fatalf("p1 empty extra_content.google should be pruned; part=%s", p1.Raw)
		}
		if got := p1.Get("extra_content.sibling").String(); got != "keep" {
			t.Fatalf("p1 extra_content.sibling = %q, want keep; part=%s", got, p1.Raw)
		}
	})
}

func TestSanitizeAntigravityClaudeGeminiRequestSignatures_CamelCaseExtraContentThoughtSignature(t *testing.T) {
	nativeSig := testAntigravityGeminiClaudeSignature(t)
	canonicalSig, ok := signature.CompatibleAntigravityClaudeThinkingSignature(nativeSig)
	if !ok {
		t.Fatal("test Claude signature should be compatible with Antigravity Claude")
	}

	t.Run("strips_from_function_call_and_prunes_empty_shell", func(t *testing.T) {
		inputJSON := []byte(`{"project":"","model":"claude-opus-5-5-high","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]},{"role":"model","parts":[{"functionCall":{"name":"fn","args":{}},"extra_content":{"google":{"thoughtSignature":"sig-fc"}}}]}]}}`)
		output := SanitizeAntigravityClaudeGeminiRequestSignatures("claude-opus-5-5-high", inputJSON)
		part := ojson.GetBytesNoCopy(output, "request.contents.1.parts.0")

		if part.Get("extra_content").Exists() {
			t.Fatalf("extra_content.google.thoughtSignature should be stripped and empty shell pruned; part=%s", part.Raw)
		}
		if part.Get("thoughtSignature").Exists() {
			t.Fatalf("functionCall part should not retain thoughtSignature; part=%s", part.Raw)
		}
	})

	t.Run("preserves_non_empty_sibling_fields_on_strip", func(t *testing.T) {
		inputJSON := []byte(`{"project":"","model":"claude-opus-5-5-high","request":{"contents":[{"role":"model","parts":[{"functionCall":{"name":"fn1","args":{}},"extra_content":{"google":{"thoughtSignature":"sig-fc","other":"keep"}}},{"text":"answer","extra_content":{"google":{"thoughtSignature":"sig-text"},"sibling":"keep"}}]}]}}`)
		output := SanitizeAntigravityClaudeGeminiRequestSignatures("claude-opus-5-5-high", inputJSON)

		p0 := ojson.GetBytesNoCopy(output, "request.contents.0.parts.0")
		if p0.Get("extra_content.google.thoughtSignature").Exists() {
			t.Fatalf("p0 extra_content.google.thoughtSignature should be removed; part=%s", p0.Raw)
		}
		if got := p0.Get("extra_content.google.other").String(); got != "keep" {
			t.Fatalf("p0 extra_content.google.other = %q, want keep; part=%s", got, p0.Raw)
		}

		p1 := ojson.GetBytesNoCopy(output, "request.contents.0.parts.1")
		if p1.Get("extra_content.google").Exists() {
			t.Fatalf("p1 empty extra_content.google should be pruned; part=%s", p1.Raw)
		}
		if got := p1.Get("extra_content.sibling").String(); got != "keep" {
			t.Fatalf("p1 extra_content.sibling = %q, want keep; part=%s", got, p1.Raw)
		}
	})

	t.Run("canonicalizes_thought_part_and_prunes_empty_shell", func(t *testing.T) {
		inputJSON := []byte(`{"project":"","model":"claude-opus-5-5-high","request":{"contents":[{"role":"model","parts":[{"text":"reasoning","thought":true,"extra_content":{"google":{"thoughtSignature":"` + canonicalSig + `"}}}]}]}}`)
		output := SanitizeAntigravityClaudeGeminiRequestSignatures("claude-opus-5-5-high", inputJSON)
		part := ojson.GetBytesNoCopy(output, "request.contents.0.parts.0")

		if got := part.Get("thoughtSignature").String(); got != canonicalSig {
			t.Fatalf("thoughtSignature = %q, want %q; part=%s", got, canonicalSig, part.Raw)
		}
		if part.Get("extra_content").Exists() {
			t.Fatalf("empty extra_content shell should be pruned; part=%s", part.Raw)
		}
	})

	t.Run("dual_alias_empty_camel_preserves_valid_snake_thought_part", func(t *testing.T) {
		inputJSON := []byte(`{"project":"","model":"claude-opus-5-5-high","request":{"contents":[{"role":"model","parts":[{"text":"reasoning","thought":true,"extra_content":{"google":{"thoughtSignature":"","thought_signature":"` + canonicalSig + `"}}}]}]}}`)
		output := SanitizeAntigravityClaudeGeminiRequestSignatures("claude-opus-5-5-high", inputJSON)
		part := ojson.GetBytesNoCopy(output, "request.contents.0.parts.0")

		if got := part.Get("text").String(); got != "reasoning" {
			t.Fatalf("thought text = %q, want reasoning; output=%s", got, output)
		}
		if got := part.Get("thoughtSignature").String(); got != canonicalSig {
			t.Fatalf("thoughtSignature = %q, want %q; part=%s", got, canonicalSig, part.Raw)
		}
		if part.Get("extra_content").Exists() {
			t.Fatalf("empty extra_content shell should be pruned; part=%s", part.Raw)
		}
	})

	t.Run("dual_alias_empty_snake_falls_back_to_valid_camel_thought_part", func(t *testing.T) {
		inputJSON := []byte(`{"project":"","model":"claude-opus-5-5-high","request":{"contents":[{"role":"model","parts":[{"text":"reasoning","thought":true,"extra_content":{"google":{"thought_signature":"","thoughtSignature":"` + canonicalSig + `"}}}]}]}}`)
		output := SanitizeAntigravityClaudeGeminiRequestSignatures("claude-opus-5-5-high", inputJSON)
		part := ojson.GetBytesNoCopy(output, "request.contents.0.parts.0")

		if got := part.Get("text").String(); got != "reasoning" {
			t.Fatalf("thought text = %q, want reasoning; output=%s", got, output)
		}
		if got := part.Get("thoughtSignature").String(); got != canonicalSig {
			t.Fatalf("thoughtSignature = %q, want %q; part=%s", got, canonicalSig, part.Raw)
		}
		if part.Get("extra_content").Exists() {
			t.Fatalf("empty extra_content shell should be pruned; part=%s", part.Raw)
		}
	})

	t.Run("dual_alias_prefers_non_empty_snake_over_camel", func(t *testing.T) {
		inputJSON := []byte(`{"project":"","model":"claude-opus-5-5-high","request":{"contents":[{"role":"model","parts":[{"text":"reasoning","thought":true,"extra_content":{"google":{"thoughtSignature":"invalid-camel","thought_signature":"` + canonicalSig + `"}}}]}]}}`)
		output := SanitizeAntigravityClaudeGeminiRequestSignatures("claude-opus-5-5-high", inputJSON)
		part := ojson.GetBytesNoCopy(output, "request.contents.0.parts.0")

		if got := part.Get("text").String(); got != "reasoning" {
			t.Fatalf("thought text = %q, want reasoning; output=%s", got, output)
		}
		if got := part.Get("thoughtSignature").String(); got != canonicalSig {
			t.Fatalf("thoughtSignature = %q, want %q; part=%s", got, canonicalSig, part.Raw)
		}
		if part.Get("extra_content").Exists() {
			t.Fatalf("empty extra_content shell should be pruned; part=%s", part.Raw)
		}
	})
}

func TestSanitizeAntigravityClaudeGeminiRequestSignatures_IgnoresNestedToolArgsAndResponseSignatureKeys(t *testing.T) {
	inputJSON := []byte(`{
		"project": "",
		"model": "claude-sonnet-4-6",
		"request": {
			"contents": [
				{
					"role": "model",
					"parts": [
						{
							"functionCall": {
								"name": "inspect_camel",
								"args": {
									"thoughtSignature": "user_arg_sig",
									"nested": {"thought_signature": "user_nested_arg_sig"}
								}
							}
						},
						{
							"function_call": {
								"name": "inspect_snake",
								"args": {
									"thought_signature": "user_snake_arg_sig"
								}
							}
						}
					]
				},
				{
					"role": "user",
					"parts": [
						{
							"functionResponse": {
								"name": "inspect_camel",
								"response": {
									"thoughtSignature": "user_resp_sig"
								}
							}
						},
						{
							"function_response": {
								"name": "inspect_snake",
								"response": {
									"thought_signature": "user_snake_resp_sig"
								}
							}
						}
					]
				}
			]
		}
	}`)

	output := SanitizeAntigravityClaudeGeminiRequestSignatures("claude-sonnet-4-6", inputJSON)
	if string(output) != string(inputJSON) {
		t.Fatalf("expected payload with signature-like keys inside tool args/response to remain unchanged, got: %s", string(output))
	}
}

func TestSanitizeAntigravityClaudeGeminiRequestSignatures_StripsSnakeCaseFunctionCallAndResponseSignatures(t *testing.T) {
	inputJSON := []byte(`{
		"project": "",
		"model": "claude-sonnet-4-6",
		"request": {
			"contents": [
				{
					"role": "model",
					"parts": [
						{"function_call": {"name": "a", "args": {}, "thoughtSignature": "bad1"}},
						{"function_call": {"name": "b", "args": {}, "thought_signature": "bad2"}},
						{"function_call": {"name": "c1", "thoughtSignature": "hidden"}, "function_call": {"name": "c2", "args": {}}}
					]
				},
				{
					"role": "user",
					"parts": [
						{"function_response": {"name": "a", "response": {"ok": true}, "thoughtSignature": "bad3"}},
						{"function_response": {"name": "b", "response": {"ok": true}, "thought_signature": "bad4"}},
						{"function_response": {"name": "c1", "response": {}, "thought_signature": "hidden"}, "function_response": {"name": "c2", "response": {"ok": true}}}
					]
				}
			]
		}
	}`)

	output := SanitizeAntigravityClaudeGeminiRequestSignatures("claude-sonnet-4-6", inputJSON)
	for i := 0; i < 3; i++ {
		part := ojson.GetBytesNoCopy(output, fmt.Sprintf("request.contents.0.parts.%d", i))
		if part.Get("function_call.thoughtSignature").Exists() || part.Get("function_call.thought_signature").Exists() {
			t.Fatalf("model part %d still has function_call signature: %s", i, part.Raw)
		}
		if strings.Contains(part.Raw, "hidden") {
			t.Fatalf("model part %d still has shadowed signature: %s", i, part.Raw)
		}
	}
	for i := 0; i < 3; i++ {
		part := ojson.GetBytesNoCopy(output, fmt.Sprintf("request.contents.1.parts.%d", i))
		if part.Get("function_response.thoughtSignature").Exists() || part.Get("function_response.thought_signature").Exists() {
			t.Fatalf("user part %d still has function_response signature: %s", i, part.Raw)
		}
		if strings.Contains(part.Raw, "hidden") {
			t.Fatalf("user part %d still has shadowed signature: %s", i, part.Raw)
		}
	}
}

func TestConvertGeminiRequestToAntigravity_NormalizesParametersJSONSchemaSnakeCase(t *testing.T) {
	inputJSON := []byte(`{
		"contents": [{"role": "user", "parts": [{"text": "hello"}]}],
		"tools": [{
			"function_declarations": [{
				"name": "search",
				"parameters_json_schema": {
					"type": 6,
					"minProperties": "1",
					"properties": {
						"query": {"type": 1, "minLength": "2"},
						"tags": {"type": 5, "items": {"type": 1}}
					}
				}
			}]
		}]
	}`)

	out, err := ConvertGeminiRequestToAntigravity("gemini-3-flash", inputJSON, false)
	if err != nil {
		t.Fatalf("ConvertGeminiRequestToAntigravity returned error: %v", err)
	}

	schema := ojson.GetBytesNoCopy(out, "request.tools.0.function_declarations.0.parameters_json_schema")
	for _, tc := range []struct {
		path string
		want string
	}{
		{"type", "object"},
		{"properties.query.type", "string"},
		{"properties.tags.type", "array"},
		{"properties.tags.items.type", "string"},
	} {
		got := schema.Get(tc.path)
		if got.Type != ojson.String || got.String() != tc.want {
			t.Errorf("parameters_json_schema.%s = %s (type %v), want string %q; schema=%s", tc.path, got.Raw, got.Type, tc.want, schema.Raw)
		}
	}
	if got := schema.Get("minProperties"); got.Type != ojson.Number || got.Int() != 1 {
		t.Errorf("parameters_json_schema.minProperties = %s (type %v), want number 1", got.Raw, got.Type)
	}
	if got := schema.Get("properties.query.minLength"); got.Type != ojson.Number || got.Int() != 2 {
		t.Errorf("parameters_json_schema.properties.query.minLength = %s (type %v), want number 2", got.Raw, got.Type)
	}
}

func TestConvertGeminiRequestToAntigravity_NormalizesSnakeCaseFunctionResponsePartsMedia(t *testing.T) {
	inputJSON := []byte(`{
		"contents": [
			{"role": "model", "parts": [{"function_call": {"name": "read", "args": {}}}]},
			{"role": "user", "parts": [{
				"function_response": {
					"name": "read",
					"response": {"output": "ok"},
					"parts": [
						{"inline_data": {"mime_type": "image/png", "data": "QUJD"}},
						{"file_data": {"mime_type": "application/pdf", "file_uri": "gs://bucket/doc.pdf"}}
					]
				}
			}]}
		]
	}`)

	out, err := ConvertGeminiRequestToAntigravity("gemini-3-flash", inputJSON, false)
	if err != nil {
		t.Fatalf("ConvertGeminiRequestToAntigravity returned error: %v", err)
	}

	parts := ojson.GetBytesNoCopy(out, "request.contents.1.parts.0.function_response.parts").Array()
	if len(parts) != 2 {
		t.Fatalf("expected 2 function_response.parts, got %d; out=%s", len(parts), out)
	}
	if got := parts[0].Get("inlineData.mimeType").String(); got != "image/png" {
		t.Errorf("parts[0].inlineData.mimeType = %q, want image/png; part=%s", got, parts[0].Raw)
	}
	if got := parts[0].Get("inlineData.data").String(); got != "QUJD" {
		t.Errorf("parts[0].inlineData.data = %q, want QUJD; part=%s", got, parts[0].Raw)
	}
	if parts[0].Get("inline_data").Exists() {
		t.Errorf("parts[0].inline_data should be removed; part=%s", parts[0].Raw)
	}
	if got := parts[1].Get("fileData.mimeType").String(); got != "application/pdf" {
		t.Errorf("parts[1].fileData.mimeType = %q, want application/pdf; part=%s", got, parts[1].Raw)
	}
	if got := parts[1].Get("fileData.fileUri").String(); got != "gs://bucket/doc.pdf" {
		t.Errorf("parts[1].fileData.fileUri = %q, want gs://bucket/doc.pdf; part=%s", got, parts[1].Raw)
	}
	if parts[1].Get("file_data").Exists() {
		t.Errorf("parts[1].file_data should be removed; part=%s", parts[1].Raw)
	}
}

func TestConvertGeminiRequestToAntigravity_PreservesMixedSnakeCaseFunctionCallAndCamelCaseResponse(t *testing.T) {
	inputJSON := []byte(`{
		"contents": [
			{"role": "user", "parts": [{"text": "read file"}]},
			{"role": "model", "parts": [{"function_call": {"id": "call_1", "name": "read", "args": {}}}]},
			{"role": "user", "parts": [{"functionResponse": {"id": "call_1", "name": "read", "response": {"content": "ok"}}}]}
		]
	}`)

	out, err := ConvertGeminiRequestToAntigravity("gemini-3-flash", inputJSON, false)
	if err != nil {
		t.Fatalf("ConvertGeminiRequestToAntigravity returned error: %v", err)
	}

	contents := ojson.GetBytesNoCopy(out, "request.contents").Array()
	if len(contents) != 3 {
		t.Fatalf("expected 3 content turns, got %d; out=%s", len(contents), out)
	}
	if got := contents[2].Get("role").String(); got != "user" {
		t.Errorf("contents[2].role = %q, want user; out=%s", got, out)
	}
	if got := contents[2].Get("parts.0.functionResponse.id").String(); got != "call_1" {
		t.Errorf("contents[2].parts[0].functionResponse.id = %q, want call_1; out=%s", got, out)
	}
	if got := contents[2].Get("parts.0.functionResponse.name").String(); got != "read" {
		t.Errorf("contents[2].parts[0].functionResponse.name = %q, want read; out=%s", got, out)
	}
}

func TestConvertGeminiRequestToAntigravity_PreservesOmittedRoleFunctionCallWithSnakeCaseResponse(t *testing.T) {
	inputJSON := []byte(`{
		"contents": [
			{"role": "user", "parts": [{"text": "read file"}]},
			{"parts": [{"functionCall": {"id": "call_1", "name": "read", "args": {}}}]},
			{"role": "user", "parts": [{"function_response": {"id": "call_1", "name": "read", "response": {"content": "ok"}}}]}
		]
	}`)

	out, err := ConvertGeminiRequestToAntigravity("gemini-3-flash", inputJSON, false)
	if err != nil {
		t.Fatalf("ConvertGeminiRequestToAntigravity returned error: %v", err)
	}

	contents := ojson.GetBytesNoCopy(out, "request.contents").Array()
	if len(contents) != 3 {
		t.Fatalf("expected 3 content turns, got %d; out=%s", len(contents), out)
	}
	if got := contents[1].Get("role").String(); got != "model" {
		t.Errorf("contents[1].role = %q, want model; out=%s", got, out)
	}
	if got := contents[2].Get("role").String(); got != "user" {
		t.Errorf("contents[2].role = %q, want user; out=%s", got, out)
	}
	if got := contents[2].Get("parts.0.function_response.id").String(); got != "call_1" {
		t.Errorf("contents[2].parts[0].function_response.id = %q, want call_1; out=%s", got, out)
	}
	if got := contents[2].Get("parts.0.function_response.name").String(); got != "read" {
		t.Errorf("contents[2].parts[0].function_response.name = %q, want read; out=%s", got, out)
	}
}

func TestFixCLIToolResponse_SnakeCaseAndMixedCasing(t *testing.T) {
	t.Run("mixed_function_call_and_functionResponse", func(t *testing.T) {
		input := []byte(`{
			"request": {
				"contents": [
					{"role": "user", "parts": [{"text": "read file"}]},
					{"role": "model", "parts": [{"function_call": {"id": "call_1", "name": "read", "args": {}}}]},
					{"role": "user", "parts": [{"functionResponse": {"id": "call_1", "name": "read", "response": {"content": "ok"}}}]}
				]
			}
		}`)

		out, err := fixCLIToolResponse(input)
		if err != nil {
			t.Fatalf("fixCLIToolResponse failed: %v", err)
		}
		contents := ojson.GetBytesNoCopy(out, "request.contents").Array()
		if len(contents) != 3 {
			t.Fatalf("expected 3 contents, got %d; out=%s", len(contents), out)
		}
		if got := contents[2].Get("role").String(); got != "function" {
			t.Errorf("contents[2].role = %q, want function; out=%s", got, out)
		}
		if got := contents[2].Get("parts.0.functionResponse.name").String(); got != "read" {
			t.Errorf("contents[2].parts[0].functionResponse.name = %q, want read; out=%s", got, out)
		}
	})

	t.Run("mixed_functionCall_and_function_response_with_sibling_inline_data_and_empty_name", func(t *testing.T) {
		input := []byte(`{
			"request": {
				"contents": [
					{"role": "model", "parts": [{"functionCall": {"id": "c1", "name": "screenshot", "args": {}}}]},
					{"role": "user", "parts": [
						{"function_response": {"id": "c1", "name": "", "response": {"ok": true}}},
						{"inline_data": {"mime_type": "image/png", "data": "QUJD"}}
					]}
				]
			}
		}`)

		out, err := fixCLIToolResponse(input)
		if err != nil {
			t.Fatalf("fixCLIToolResponse failed: %v", err)
		}
		contents := ojson.GetBytesNoCopy(out, "request.contents").Array()
		if len(contents) != 2 {
			t.Fatalf("expected 2 contents, got %d; out=%s", len(contents), out)
		}
		if got := contents[1].Get("role").String(); got != "function" {
			t.Errorf("contents[1].role = %q, want function; out=%s", got, out)
		}
		part := contents[1].Get("parts.0")
		if part.Get("functionResponse").Exists() {
			t.Errorf("unexpected sibling camelCase functionResponse injected into snake_case part: %s", part.Raw)
		}
		if got := part.Get("function_response.name").String(); got != "screenshot" {
			t.Errorf("function_response.name = %q, want screenshot; part=%s", got, part.Raw)
		}
		if got := part.Get("function_response.parts.0.inlineData.data").String(); got != "QUJD" {
			t.Errorf("function_response.parts[0].inlineData.data = %q, want QUJD; part=%s", got, part.Raw)
		}
	})

	t.Run("snake_case_parallel_calls_select_by_id_and_drop_excess", func(t *testing.T) {
		input := []byte(`{
			"request": {
				"contents": [
					{"role": "model", "parts": [
						{"function_call": {"id": "c1", "name": "a", "args": {}}},
						{"function_call": {"id": "c2", "name": "b", "args": {}}}
					]},
					{"role": "user", "parts": [
						{"function_response": {"id": "c3", "name": "extra", "response": {"v": 3}}},
						{"function_response": {"id": "c2", "name": "b", "response": {"v": 2}}},
						{"function_response": {"id": "c1", "name": "a", "response": {"v": 1}}}
					]}
				]
			}
		}`)

		out, err := fixCLIToolResponse(input)
		if err != nil {
			t.Fatalf("fixCLIToolResponse failed: %v", err)
		}
		parts := ojson.GetBytesNoCopy(out, "request.contents.1.parts").Array()
		if len(parts) != 2 {
			t.Fatalf("expected 2 matched function_response parts, got %d; out=%s", len(parts), out)
		}
		if parts[0].Get("functionResponse").Exists() || parts[1].Get("functionResponse").Exists() {
			t.Errorf("unexpected sibling camelCase functionResponse injected; out=%s", out)
		}
		if got := parts[0].Get("function_response.id").String(); got != "c1" {
			t.Errorf("parts[0].function_response.id = %q, want c1; out=%s", got, out)
		}
		if got := parts[1].Get("function_response.id").String(); got != "c2" {
			t.Errorf("parts[1].function_response.id = %q, want c2; out=%s", got, out)
		}
	})

	t.Run("snake_case_consecutive_function_response_turns_grouped", func(t *testing.T) {
		input := []byte(`{
			"request": {
				"contents": [
					{"role": "model", "parts": [
						{"function_call": {"id": "c1", "name": "a", "args": {}}},
						{"function_call": {"id": "c2", "name": "b", "args": {}}}
					]},
					{"role": "user", "parts": [{"function_response": {"id": "c1", "name": "a", "response": {"v": 1}}}]},
					{"role": "user", "parts": [{"function_response": {"id": "c2", "name": "b", "response": {"v": 2}}}]}
				]
			}
		}`)

		out, err := fixCLIToolResponse(input)
		if err != nil {
			t.Fatalf("fixCLIToolResponse failed: %v", err)
		}
		contents := ojson.GetBytesNoCopy(out, "request.contents").Array()
		if len(contents) != 2 {
			t.Fatalf("expected 2 contents after grouping, got %d; out=%s", len(contents), out)
		}
		parts := contents[1].Get("parts").Array()
		if len(parts) != 2 {
			t.Fatalf("expected 2 grouped parts, got %d; out=%s", len(parts), out)
		}
		if got := parts[0].Get("function_response.id").String(); got != "c1" {
			t.Errorf("parts[0].function_response.id = %q, want c1; out=%s", got, out)
		}
		if got := parts[1].Get("function_response.id").String(); got != "c2" {
			t.Errorf("parts[1].function_response.id = %q, want c2; out=%s", got, out)
		}
	})

	t.Run("snake_case_equal_count_out_of_order_backfills_name_by_id", func(t *testing.T) {
		input := []byte(`{
			"request": {
				"contents": [
					{"role": "model", "parts": [
						{"function_call": {"id": "c1", "name": "read", "args": {}}},
						{"function_call": {"id": "c2", "name": "write", "args": {}}}
					]},
					{"role": "user", "parts": [
						{"function_response": {"id": "c2", "name": "", "response": {"v": 2}}},
						{"function_response": {"id": "c1", "name": "", "response": {"v": 1}}}
					]}
				]
			}
		}`)

		out, err := fixCLIToolResponse(input)
		if err != nil {
			t.Fatalf("fixCLIToolResponse failed: %v", err)
		}
		parts := ojson.GetBytesNoCopy(out, "request.contents.1.parts").Array()
		if len(parts) != 2 {
			t.Fatalf("expected 2 function_response parts, got %d; out=%s", len(parts), out)
		}
		if parts[0].Get("functionResponse").Exists() || parts[1].Get("functionResponse").Exists() {
			t.Errorf("unexpected sibling camelCase functionResponse injected; out=%s", out)
		}
		if gotID, gotName := parts[0].Get("function_response.id").String(), parts[0].Get("function_response.name").String(); gotID != "c2" || gotName != "write" {
			t.Errorf("parts[0] = (%q, %q), want (c2, write); out=%s", gotID, gotName, out)
		}
		if gotID, gotName := parts[1].Get("function_response.id").String(), parts[1].Get("function_response.name").String(); gotID != "c1" || gotName != "read" {
			t.Errorf("parts[1] = (%q, %q), want (c1, read); out=%s", gotID, gotName, out)
		}
	})
}

func TestNormalizeAntigravitySystemInstruction_NullAndNonObject(t *testing.T) {
	t.Run("camelCase null systemInstruction is removed", func(t *testing.T) {
		input := []byte(`{"systemInstruction":null,"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`)
		out, errConvert := ConvertGeminiRequestToAntigravity("gemini-3-flash", input, false)
		if errConvert != nil {
			t.Fatalf("ConvertGeminiRequestToAntigravity failed: %v", errConvert)
		}
		if sys := ojson.GetBytesNoCopy(out, "request.systemInstruction"); sys.Exists() {
			t.Fatalf("expected null systemInstruction to be removed, got: %s", sys.Raw)
		}
	})

	t.Run("snake_case null system_instruction is removed", func(t *testing.T) {
		input := []byte(`{"system_instruction":null,"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`)
		out, errConvert := ConvertGeminiRequestToAntigravity("gemini-3-flash", input, false)
		if errConvert != nil {
			t.Fatalf("ConvertGeminiRequestToAntigravity failed: %v", errConvert)
		}
		if sys := ojson.GetBytesNoCopy(out, "request.system_instruction"); sys.Exists() {
			t.Fatalf("expected system_instruction to be removed, got: %s", sys.Raw)
		}
		if sys := ojson.GetBytesNoCopy(out, "request.systemInstruction"); sys.Exists() {
			t.Fatalf("expected null system_instruction not to produce systemInstruction, got: %s", sys.Raw)
		}
	})

	t.Run("non-object systemInstruction is not mutated into role user", func(t *testing.T) {
		for _, rawVal := range []string{`123`, `true`, `[]`, `"be brief"`} {
			doc := ojson.NewDocString(`{"request":{"systemInstruction":` + rawVal + `,"contents":[{"role":"user","parts":[{"text":"hello"}]}]}}`)
			NormalizeAntigravityRequestDoc(doc)
			sys := doc.Get("request.systemInstruction")
			if sys.IsObject() {
				t.Fatalf("non-object systemInstruction (%s) mutated into object: %s", rawVal, sys.Raw)
			}
			if sys.Raw != rawVal {
				t.Fatalf("non-object systemInstruction = %s, want %s", sys.Raw, rawVal)
			}
		}
	})

	t.Run("direct NormalizeAntigravityRequestDoc removes null systemInstruction", func(t *testing.T) {
		doc := ojson.NewDocString(`{"request":{"systemInstruction":null,"contents":[{"role":"user","parts":[{"text":"hello"}]}]}}`)
		NormalizeAntigravityRequestDoc(doc)
		if sys := doc.Get("request.systemInstruction"); sys.Exists() {
			t.Fatalf("expected null request.systemInstruction to be removed, got: %s", sys.Raw)
		}
	})
}

func TestConvertGeminiRequestToAntigravity_AnthropicAliasesSanitizeUnsignedThoughts(t *testing.T) {
	inputJSON := []byte(`{
		"contents": [
			{"role": "user", "parts": [{"text": "hi"}]},
			{
				"role": "model",
				"parts": [
					{"thought": true, "text": "secret thought"},
					{"text": "hello"},
					{"functionCall": {"name": "lookup", "args": {}}, "thoughtSignature": "gemini_sig_123"}
				]
			}
		]
	}`)

	models := []string{
		"claude-opus-5-5-high",
		"fable-5",
		"opus-4-6",
		"sonnet-4-6",
		"haiku-4-5",
		"anthropic/custom",
		"anthropic/custom-gpt",
	}
	for _, model := range models {
		t.Run(model, func(t *testing.T) {
			out, errConvert := ConvertGeminiRequestToAntigravity(model, inputJSON, false)
			if errConvert != nil {
				t.Fatalf("ConvertGeminiRequestToAntigravity(%q) error = %v", model, errConvert)
			}
			parts := ojson.GetBytesNoCopy(out, "request.contents.1.parts").Array()
			if len(parts) != 2 {
				t.Fatalf("model %q: expected unsigned thought part to be stripped leaving 2 parts, got %d: %s", model, len(parts), string(out))
			}
			for _, part := range parts {
				if part.Get("thought").Bool() {
					t.Fatalf("model %q: unsigned thought part was not stripped: %s", model, part.Raw)
				}
				if part.Get("functionCall").Exists() && part.Get("thoughtSignature").Exists() {
					t.Fatalf("model %q: functionCall thoughtSignature was not stripped: %s", model, part.Raw)
				}
			}
		})
	}

	t.Run("provider:opus-4-6_matches_executor_non_anthropic_branch", func(t *testing.T) {
		out, errConvert := ConvertGeminiRequestToAntigravity("provider:opus-4-6", inputJSON, false)
		if errConvert != nil {
			t.Fatalf("ConvertGeminiRequestToAntigravity(provider:opus-4-6) error = %v", errConvert)
		}
		parts := ojson.GetBytesNoCopy(out, "request.contents.1.parts").Array()
		if len(parts) != 3 || !parts[0].Get("thought").Bool() {
			t.Fatalf("expected provider:opus-4-6 to follow non-Claude Gemini branch matching executor, got: %s", string(out))
		}
	})
}

func TestNormalizeAntigravityInlineDataPart_RequiresObject(t *testing.T) {
	t.Run("null_inlineData_falls_back_to_inline_data", func(t *testing.T) {
		part := ojson.Parse(`{"inlineData":null,"inline_data":{"mime_type":"image/png","data":"QUJD"}}`)
		got, ok := normalizeAntigravityInlineDataPart(part)
		if !ok {
			t.Fatalf("normalizeAntigravityInlineDataPart() ok = false, want true")
		}
		if mimeType := ojson.GetBytesNoCopy(got, "inlineData.mimeType").String(); mimeType != "image/png" {
			t.Errorf("inlineData.mimeType = %q, want image/png; got=%s", mimeType, got)
		}
		if data := ojson.GetBytesNoCopy(got, "inlineData.data").String(); data != "QUJD" {
			t.Errorf("inlineData.data = %q, want QUJD; got=%s", data, got)
		}
	})

	t.Run("non_object_inlineData_falls_back_to_inline_data", func(t *testing.T) {
		for _, rawVal := range []string{`false`, `"bad"`, `123`, `[]`} {
			part := ojson.Parse(`{"inlineData":` + rawVal + `,"inline_data":{"mime_type":"image/jpeg","data":"WFlZ"}}`)
			got, ok := normalizeAntigravityInlineDataPart(part)
			if !ok {
				t.Fatalf("inlineData=%s: normalizeAntigravityInlineDataPart() ok = false, want true", rawVal)
			}
			if data := ojson.GetBytesNoCopy(got, "inlineData.data").String(); data != "WFlZ" {
				t.Errorf("inlineData=%s: inlineData.data = %q, want WFlZ; got=%s", rawVal, data, got)
			}
		}
	})

	t.Run("null_or_non_object_inline_data_and_part_return_false", func(t *testing.T) {
		cases := []string{
			`{"inline_data":null}`,
			`{"inline_data":"QUJD"}`,
			`{"inlineData":null,"inline_data":null}`,
			`null`,
			`"text"`,
			`[]`,
		}
		for _, raw := range cases {
			if got, ok := normalizeAntigravityInlineDataPart(ojson.Parse(raw)); ok {
				t.Errorf("input %s: ok = true (got=%s), want false", raw, got)
			}
		}
	})

	t.Run("camelCase_object_takes_precedence", func(t *testing.T) {
		part := ojson.Parse(`{"inlineData":{"mimeType":"image/png","data":"CAMEL"},"inline_data":{"mime_type":"image/jpeg","data":"SNAKE"}}`)
		got, ok := normalizeAntigravityInlineDataPart(part)
		if !ok {
			t.Fatalf("normalizeAntigravityInlineDataPart() ok = false, want true")
		}
		if data := ojson.GetBytesNoCopy(got, "inlineData.data").String(); data != "CAMEL" {
			t.Errorf("inlineData.data = %q, want CAMEL; got=%s", data, got)
		}
	})
}

func TestFunctionResponseFieldKey_RequiresObject(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "null_functionResponse_falls_back_to_function_response",
			raw:  `{"functionResponse":null,"function_response":{"name":"read","response":{"ok":true}}}`,
			want: "function_response",
		},
		{
			name: "non_object_functionResponse_falls_back_to_function_response",
			raw:  `{"functionResponse":"bad","function_response":{"name":"read","response":{"ok":true}}}`,
			want: "function_response",
		},
		{
			name: "null_function_response_returns_empty",
			raw:  `{"function_response":null}`,
			want: "",
		},
		{
			name: "non_object_function_response_returns_empty",
			raw:  `{"function_response":[]}`,
			want: "",
		},
		{
			name: "both_null_returns_empty",
			raw:  `{"functionResponse":null,"function_response":null}`,
			want: "",
		},
		{
			name: "non_object_part_returns_empty",
			raw:  `[]`,
			want: "",
		},
		{
			name: "camelCase_object_takes_precedence",
			raw:  `{"functionResponse":{"name":"a"},"function_response":{"name":"b"}}`,
			want: "functionResponse",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := functionResponseFieldKey(ojson.Parse(tc.raw)); got != tc.want {
				t.Errorf("functionResponseFieldKey(%s) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestFixCLIToolResponse_NullCamelCaseShadowing(t *testing.T) {
	t.Run("null_inlineData_does_not_drop_sibling_inline_data_image", func(t *testing.T) {
		input := []byte(`{
			"contents": [
				{"role": "model", "parts": [{"functionCall": {"id": "c1", "name": "screenshot", "args": {}}}]},
				{"role": "user", "parts": [
					{"functionResponse": {"id": "c1", "name": "screenshot", "response": {"ok": true}}},
					{"inlineData": null, "inline_data": {"mime_type": "image/png", "data": "QUJD"}}
				]}
			]
		}`)

		out, errConvert := ConvertGeminiRequestToAntigravity("gemini-3-flash", input, false)
		if errConvert != nil {
			t.Fatalf("ConvertGeminiRequestToAntigravity failed: %v", errConvert)
		}
		contents := ojson.GetBytesNoCopy(out, "request.contents").Array()
		if len(contents) != 2 {
			t.Fatalf("expected 2 contents with image attached to functionResponse, got %d; out=%s", len(contents), out)
		}
		inline := contents[1].Get("parts.0.functionResponse.parts.0.inlineData")
		if got := inline.Get("mimeType").String(); got != "image/png" {
			t.Errorf("attached inlineData.mimeType = %q, want image/png; out=%s", got, out)
		}
		if got := inline.Get("data").String(); got != "QUJD" {
			t.Errorf("attached inlineData.data = %q, want QUJD; out=%s", got, out)
		}
	})

	t.Run("null_functionResponse_attaches_image_and_backfills_name_on_function_response", func(t *testing.T) {
		input := []byte(`{
			"request": {
				"contents": [
					{"role": "model", "parts": [{"functionCall": {"id": "c1", "name": "screenshot", "args": {}}}]},
					{"role": "user", "parts": [
						{"functionResponse": null, "function_response": {"id": "c1", "name": "", "response": {"ok": true}}},
						{"inlineData": null, "inline_data": {"mime_type": "image/png", "data": "QUJD"}}
					]}
				]
			}
		}`)

		out, errFix := fixCLIToolResponse(input)
		if errFix != nil {
			t.Fatalf("fixCLIToolResponse failed: %v", errFix)
		}
		contents := ojson.GetBytesNoCopy(out, "request.contents").Array()
		if len(contents) != 2 {
			t.Fatalf("expected 2 contents, got %d; out=%s", len(contents), out)
		}
		part := contents[1].Get("parts.0")
		if fr := part.Get("functionResponse"); fr.Type != ojson.Null {
			t.Errorf("functionResponse should remain null, got type=%v raw=%s; part=%s", fr.Type, fr.Raw, part.Raw)
		}
		if got := part.Get("function_response.name").String(); got != "screenshot" {
			t.Errorf("function_response.name = %q, want screenshot; part=%s", got, part.Raw)
		}
		inline := part.Get("function_response.parts.0.inlineData")
		if got := inline.Get("mimeType").String(); got != "image/png" {
			t.Errorf("function_response.parts[0].inlineData.mimeType = %q, want image/png; part=%s", got, part.Raw)
		}
		if got := inline.Get("data").String(); got != "QUJD" {
			t.Errorf("function_response.parts[0].inlineData.data = %q, want QUJD; part=%s", got, part.Raw)
		}
	})

	t.Run("null_functionResponse_does_not_mutate_when_function_response_has_name", func(t *testing.T) {
		input := []byte(`{
			"request": {
				"contents": [
					{"role": "model", "parts": [{"functionCall": {"id": "c1", "name": "read", "args": {}}}]},
					{"role": "user", "parts": [
						{"functionResponse": null, "function_response": {"id": "c1", "name": "read", "response": {"ok": true}}}
					]}
				]
			}
		}`)

		out, errFix := fixCLIToolResponse(input)
		if errFix != nil {
			t.Fatalf("fixCLIToolResponse failed: %v", errFix)
		}
		part := ojson.GetBytesNoCopy(out, "request.contents.1.parts.0")
		if fr := part.Get("functionResponse"); fr.Type != ojson.Null {
			t.Errorf("functionResponse should remain null, got type=%v raw=%s; part=%s", fr.Type, fr.Raw, part.Raw)
		}
		if got := part.Get("function_response.name").String(); got != "read" {
			t.Errorf("function_response.name = %q, want read; part=%s", got, part.Raw)
		}
	})

	t.Run("null_functionResponse_attaches_valid_inline_data_to_function_response_not_null", func(t *testing.T) {
		input := []byte(`{
			"request": {
				"contents": [
					{"role": "model", "parts": [{"functionCall": {"id": "c1", "name": "screenshot", "args": {}}}]},
					{"role": "user", "parts": [
						{"functionResponse": null, "function_response": {"id": "c1", "name": "screenshot", "response": {"ok": true}}},
						{"inline_data": {"mime_type": "image/png", "data": "QUJD"}}
					]}
				]
			}
		}`)

		out, errFix := fixCLIToolResponse(input)
		if errFix != nil {
			t.Fatalf("fixCLIToolResponse failed: %v", errFix)
		}
		part := ojson.GetBytesNoCopy(out, "request.contents.1.parts.0")
		if fr := part.Get("functionResponse"); fr.Type != ojson.Null {
			t.Errorf("functionResponse should remain null, got type=%v raw=%s; part=%s", fr.Type, fr.Raw, part.Raw)
		}
		inline := part.Get("function_response.parts.0.inlineData")
		if got := inline.Get("mimeType").String(); got != "image/png" {
			t.Errorf("function_response.parts[0].inlineData.mimeType = %q, want image/png; part=%s", got, part.Raw)
		}
		if got := inline.Get("data").String(); got != "QUJD" {
			t.Errorf("function_response.parts[0].inlineData.data = %q, want QUJD; part=%s", got, part.Raw)
		}
	})
}

func TestSanitizeAntigravityClaudeGeminiRequestSignatures_MergesAdjacentUserTurnsAfterDroppingEmptiedModelTurn(t *testing.T) {
	nativeSig := testAntigravityGeminiClaudeSignature(t)

	t.Run("drops_unsigned_or_invalid_thinking_model_turn_and_merges_adjacent_users", func(t *testing.T) {
		inputJSON := []byte(`{
			"project": "",
			"model": "claude-sonnet-4-6",
			"request": {
				"contents": [
					{"role": "user", "parts": [{"text": "first prompt"}]},
					{"role": "model", "parts": [{"text": "unsigned reasoning", "thought": true}, {"text": "bad sig reasoning", "thought": true, "thoughtSignature": "invalid"}]},
					{"role": "user", "parts": [{"text": "follow up"}]}
				]
			}
		}`)

		output := SanitizeAntigravityClaudeGeminiRequestSignatures("claude-sonnet-4-6", inputJSON)
		contents := ojson.GetBytesNoCopy(output, "request.contents").Array()
		if len(contents) != 1 {
			t.Fatalf("contents len = %d, want 1 merged user turn; output=%s", len(contents), output)
		}
		if gotRole := contents[0].Get("role").String(); gotRole != "user" {
			t.Fatalf("contents[0].role = %q, want user; output=%s", gotRole, output)
		}
		parts := contents[0].Get("parts").Array()
		if len(parts) != 2 || parts[0].Get("text").String() != "first prompt" || parts[1].Get("text").String() != "follow up" {
			t.Fatalf("merged parts = %s, want [first prompt, follow up]; output=%s", contents[0].Get("parts").Raw, output)
		}
	})

	t.Run("drops_empty_text_thinking_model_turn_and_merges_adjacent_users", func(t *testing.T) {
		inputJSON := []byte(`{
			"project": "",
			"model": "claude-opus-4-6-thinking",
			"request": {
				"contents": [
					{"role": "user", "parts": [{"text": "turn 1"}]},
					{"role": "model", "parts": [{"text": "   ", "thought": true, "thoughtSignature": "` + nativeSig + `"}]},
					{"role": "user", "parts": [{"text": "turn 2"}]}
				]
			}
		}`)

		output := SanitizeAntigravityClaudeGeminiRequestSignatures("claude-opus-4-6-thinking", inputJSON)
		contents := ojson.GetBytesNoCopy(output, "request.contents").Array()
		if len(contents) != 1 {
			t.Fatalf("contents len = %d, want 1 merged user turn; output=%s", len(contents), output)
		}
		parts := contents[0].Get("parts").Array()
		if len(parts) != 2 || parts[0].Get("text").String() != "turn 1" || parts[1].Get("text").String() != "turn 2" {
			t.Fatalf("merged parts = %s, want [turn 1, turn 2]; output=%s", contents[0].Get("parts").Raw, output)
		}
	})

	t.Run("merges_consecutive_user_turns_including_function_response_in_order", func(t *testing.T) {
		inputJSON := []byte(`{
			"project": "",
			"model": "claude-sonnet-4-6",
			"request": {
				"contents": [
					{"role": "user", "parts": [{"text": "turn 1"}]},
					{"role": "model", "parts": [{"text": "drop 1", "thought": true, "thoughtSignature": "invalid"}]},
					{"role": "user", "parts": [{"functionResponse": {"id": "call-1", "name": "read", "response": {"ok": true}}}]},
					{"role": "model", "parts": [{"text": "drop 2", "thought": true}]},
					{"role": "user", "parts": [{"text": "turn 3"}]},
					{"role": "model", "parts": [{"text": "surviving answer"}]},
					{"role": "user", "parts": [{"text": "turn 4"}]}
				]
			}
		}`)

		output := SanitizeAntigravityClaudeGeminiRequestSignatures("claude-sonnet-4-6", inputJSON)
		contents := ojson.GetBytesNoCopy(output, "request.contents").Array()
		if len(contents) != 3 {
			t.Fatalf("contents len = %d, want 3 ([merged user, model, user]); output=%s", len(contents), output)
		}
		if contents[0].Get("role").String() != "user" ||
			contents[1].Get("role").String() != "model" ||
			contents[2].Get("role").String() != "user" {
			t.Fatalf("roles did not alternate: output=%s", output)
		}
		mergedParts := contents[0].Get("parts").Array()
		if len(mergedParts) != 3 ||
			mergedParts[0].Get("text").String() != "turn 1" ||
			mergedParts[1].Get("functionResponse.id").String() != "call-1" ||
			mergedParts[2].Get("text").String() != "turn 3" {
			t.Fatalf("merged parts order mismatch = %s; output=%s", contents[0].Get("parts").Raw, output)
		}
		if contents[1].Get("parts.0.text").String() != "surviving answer" ||
			contents[2].Get("parts.0.text").String() != "turn 4" {
			t.Fatalf("trailing turns mutated unexpectedly: output=%s", output)
		}
	})

	t.Run("multiple_runs_and_duplicate_or_missing_parts_preserve_order", func(t *testing.T) {
		inputJSON := []byte(`{
			"project": "",
			"model": "claude-opus-4-6-thinking",
			"request": {
				"contents": [
					{"role": "user", "parts": [{"text": "stale"}], "parts": [{"text": "run1-a"}]},
					{"role": "model", "parts": [{"text": "drop 1", "thought": true, "thoughtSignature": "invalid"}]},
					{"role": "USER", "parts": [{"text": "run1-b"}]},
					{"role": "model", "parts": [{"text": "keep middle"}]},
					{"role": "user"},
					{"role": "model", "parts": [{"text": "drop 2", "thought": true}]},
					{"role": "user", "parts": [{"text": "run2-a"}]},
					{"role": "model", "parts": [{"text": "drop 3", "thought": true}]},
					{"role": "user", "parts": [{"text": "run2-b"}]}
				]
			}
		}`)

		output := SanitizeAntigravityClaudeGeminiRequestSignatures("claude-opus-4-6-thinking", inputJSON)
		contents := ojson.GetBytesNoCopy(output, "request.contents").Array()
		if len(contents) != 3 {
			t.Fatalf("contents len = %d, want 3 ([run1, model, run2]); output=%s", len(contents), output)
		}
		run1Parts := contents[0].Get("parts").Array()
		if len(run1Parts) != 2 || run1Parts[0].Get("text").String() != "run1-a" || run1Parts[1].Get("text").String() != "run1-b" {
			t.Fatalf("run1 parts = %s, want [run1-a, run1-b]; output=%s", contents[0].Get("parts").Raw, output)
		}
		if contents[1].Get("role").String() != "model" || contents[1].Get("parts.0.text").String() != "keep middle" {
			t.Fatalf("middle model turn mutated unexpectedly: output=%s", output)
		}
		run2Parts := contents[2].Get("parts").Array()
		if len(run2Parts) != 2 || run2Parts[0].Get("text").String() != "run2-a" || run2Parts[1].Get("text").String() != "run2-b" {
			t.Fatalf("run2 parts = %s, want [run2-a, run2-b]; output=%s", contents[2].Get("parts").Raw, output)
		}
	})

	t.Run("convert_gemini_request_to_antigravity_merges_adjacent_users_for_claude_model", func(t *testing.T) {
		inputJSON := []byte(`{
			"model": "claude-opus-4-6-thinking",
			"contents": [
				{"role": "user", "parts": [{"text": "hello"}]},
				{"role": "model", "parts": [{"text": "unsigned thought", "thought": true}]},
				{"role": "user", "parts": [{"text": "continue"}]}
			]
		}`)

		output, errConvert := ConvertGeminiRequestToAntigravity("claude-opus-4-6-thinking", inputJSON, false)
		if errConvert != nil {
			t.Fatalf("ConvertGeminiRequestToAntigravity error = %v", errConvert)
		}
		contents := ojson.GetBytesNoCopy(output, "request.contents").Array()
		if len(contents) != 1 {
			t.Fatalf("contents len = %d, want 1 merged user turn; output=%s", len(contents), output)
		}
		parts := contents[0].Get("parts").Array()
		if len(parts) != 2 || parts[0].Get("text").String() != "hello" || parts[1].Get("text").String() != "continue" {
			t.Fatalf("merged parts = %s, want [hello, continue]; output=%s", contents[0].Get("parts").Raw, output)
		}
	})

	t.Run("no_dropped_turn_preserves_existing_turn_boundaries", func(t *testing.T) {
		inputJSON := []byte(`{
			"project": "",
			"model": "claude-sonnet-4-6",
			"request": {
				"contents": [
					{"role": "user", "parts": [{"text": "turn 1", "thoughtSignature": "bogus"}]},
					{"role": "user", "parts": [{"text": "turn 2"}]}
				]
			}
		}`)

		output := SanitizeAntigravityClaudeGeminiRequestSignatures("claude-sonnet-4-6", inputJSON)
		contents := ojson.GetBytesNoCopy(output, "request.contents").Array()
		if len(contents) != 2 {
			t.Fatalf("contents len = %d, want 2 when no turn was dropped; output=%s", len(contents), output)
		}
		if contents[0].Get("parts.0.thoughtSignature").Exists() {
			t.Fatalf("expected user thoughtSignature to be stripped; output=%s", output)
		}
	})

	t.Run("trailing_dropped_model_turn_does_not_merge_earlier_user_function_response_boundary", func(t *testing.T) {
		inputJSON := []byte(`{
			"project": "",
			"model": "claude-sonnet-4-6",
			"request": {
				"contents": [
					{"role": "model", "parts": [{"functionCall": {"id": "call-1", "name": "read", "args": {}}}]},
					{"role": "user", "parts": [{"functionResponse": {"id": "call-1", "name": "read", "response": {"ok": true}}}]},
					{"role": "user", "parts": [{"text": "supplemental text"}]},
					{"role": "model", "parts": [{"text": "trailing invalid thought", "thought": true, "thoughtSignature": "invalid"}]}
				]
			}
		}`)

		output := SanitizeAntigravityClaudeGeminiRequestSignatures("claude-sonnet-4-6", inputJSON)
		contents := ojson.GetBytesNoCopy(output, "request.contents").Array()
		if len(contents) != 3 {
			t.Fatalf("contents len = %d, want 3 (pre-existing [functionResponse, user] boundary preserved); output=%s", len(contents), output)
		}
		if contents[1].Get("parts.0.functionResponse.id").String() != "call-1" || len(contents[1].Get("parts").Array()) != 1 {
			t.Fatalf("functionResponse turn mutated unexpectedly: %s", contents[1].Raw)
		}
		if contents[2].Get("parts.0.text").String() != "supplemental text" || len(contents[2].Get("parts").Array()) != 1 {
			t.Fatalf("supplemental user turn mutated unexpectedly: %s", contents[2].Raw)
		}
	})

	t.Run("only_merges_user_boundary_created_by_dropped_model_turn", func(t *testing.T) {
		inputJSON := []byte(`{
			"project": "",
			"model": "claude-sonnet-4-6",
			"request": {
				"contents": [
					{"role": "model", "parts": [{"functionCall": {"id": "call-1", "name": "read", "args": {}}}]},
					{"role": "user", "parts": [{"functionResponse": {"id": "call-1", "name": "read", "response": {"ok": true}}}]},
					{"role": "user", "parts": [{"text": "supplemental text"}]},
					{"role": "model", "parts": [{"text": "drop me", "thought": true}]},
					{"role": "user", "parts": [{"text": "next question"}]}
				]
			}
		}`)

		output := SanitizeAntigravityClaudeGeminiRequestSignatures("claude-sonnet-4-6", inputJSON)
		contents := ojson.GetBytesNoCopy(output, "request.contents").Array()
		if len(contents) != 3 {
			t.Fatalf("contents len = %d, want 3 ([model, functionResponse, merged user]); output=%s", len(contents), output)
		}
		if contents[1].Get("parts.0.functionResponse.id").String() != "call-1" || len(contents[1].Get("parts").Array()) != 1 {
			t.Fatalf("pre-existing functionResponse turn should stay separate: %s", contents[1].Raw)
		}
		mergedParts := contents[2].Get("parts").Array()
		if len(mergedParts) != 2 || mergedParts[0].Get("text").String() != "supplemental text" || mergedParts[1].Get("text").String() != "next question" {
			t.Fatalf("merged user parts = %s, want [supplemental text, next question]; output=%s", contents[2].Get("parts").Raw, output)
		}
	})

	t.Run("dropped_empty_user_turn_does_not_merge_unrelated_users", func(t *testing.T) {
		inputJSON := []byte(`{
			"project": "",
			"model": "claude-sonnet-4-6",
			"request": {
				"contents": [
					{"role": "user", "parts": [{"text": "u1"}]},
					{"role": "user", "parts": []},
					{"role": "user", "parts": [{"text": "u2"}]}
				]
			}
		}`)

		output := SanitizeAntigravityClaudeGeminiRequestSignatures("claude-sonnet-4-6", inputJSON)
		contents := ojson.GetBytesNoCopy(output, "request.contents").Array()
		if len(contents) != 2 {
			t.Fatalf("contents len = %d, want 2 when only an empty user turn was dropped; output=%s", len(contents), output)
		}
	})

	t.Run("merges_single_part_object_without_losing_content", func(t *testing.T) {
		inputJSON := []byte(`{
			"project": "",
			"model": "claude-sonnet-4-6",
			"request": {
				"contents": [
					{"role": "user", "parts": {"text": "first question"}},
					{"role": "model", "parts": [{"text": "unsigned", "thought": true}]},
					{"role": "user", "parts": [{"text": "follow up"}]},
					{"role": "model", "parts": [{"text": "unsigned 2", "thought": true}]},
					{"role": "user", "parts": {"text": "third question"}}
				]
			}
		}`)

		output := SanitizeAntigravityClaudeGeminiRequestSignatures("claude-sonnet-4-6", inputJSON)
		contents := ojson.GetBytesNoCopy(output, "request.contents").Array()
		if len(contents) != 1 {
			t.Fatalf("contents len = %d, want 1 merged user turn; output=%s", len(contents), output)
		}
		parts := contents[0].Get("parts").Array()
		if len(parts) != 3 ||
			parts[0].Get("text").String() != "first question" ||
			parts[1].Get("text").String() != "follow up" ||
			parts[2].Get("text").String() != "third question" {
			t.Fatalf("merged parts = %s, want [first question, follow up, third question]; output=%s", contents[0].Get("parts").Raw, output)
		}
	})

	t.Run("preserves_unmergeable_non_array_parts_without_silent_data_loss", func(t *testing.T) {
		cases := []struct {
			name         string
			firstTurnRaw string
			wantPartsRaw string
		}{
			{
				name:         "scalar_string_parts",
				firstTurnRaw: `{"role": "user", "parts": "raw user text"}`,
				wantPartsRaw: `"raw user text"`,
			},
			{
				name:         "unrecognized_object_parts",
				firstTurnRaw: `{"role": "user", "parts": {"unknown": 1}}`,
				wantPartsRaw: `{"unknown": 1}`,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				inputJSON := []byte(`{
					"project": "",
					"model": "claude-sonnet-4-6",
					"request": {
						"contents": [
							` + tc.firstTurnRaw + `,
							{"role": "model", "parts": [{"text": "unsigned", "thought": true}]},
							{"role": "user", "parts": [{"text": "follow up"}]}
						]
					}
				}`)

				output := SanitizeAntigravityClaudeGeminiRequestSignatures("claude-sonnet-4-6", inputJSON)
				contents := ojson.GetBytesNoCopy(output, "request.contents").Array()
				if len(contents) != 2 {
					t.Fatalf("contents len = %d, want 2 preserving unmergeable turn; output=%s", len(contents), output)
				}
				if got := contents[0].Get("parts").Raw; got != tc.wantPartsRaw {
					t.Fatalf("contents[0].parts = %s, want %s; output=%s", got, tc.wantPartsRaw, output)
				}
				if got := contents[1].Get("parts.0.text").String(); got != "follow up" {
					t.Fatalf("contents[1].parts[0].text = %q, want follow up; output=%s", got, output)
				}
			})
		}
	})
}
