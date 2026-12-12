package claude

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/cache"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	internalsignature "github.com/router-for-me/CLIProxyAPI/v8/internal/signature"
	translatorcommon "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
	"github.com/sirupsen/logrus/hooks/test"
	"google.golang.org/protobuf/encoding/protowire"
)

func testAnthropicNativeSignature(t *testing.T) string {
	t.Helper()

	payload := buildClaudeSignaturePayload(t, 12, uint64Ptr(2), "claude-sonnet-4-6", true)
	signature := base64.StdEncoding.EncodeToString(payload)
	if len(signature) < cache.MinValidSignatureLen {
		t.Fatalf("test signature too short: %d", len(signature))
	}
	return signature
}

func testAntigravityClaudeSignature(t *testing.T) (string, string) {
	t.Helper()

	native := testAnthropicNativeSignature(t)
	return native, base64.StdEncoding.EncodeToString([]byte(native))
}

func testMinimalAnthropicSignature(t *testing.T) string {
	t.Helper()

	payload := buildClaudeSignaturePayload(t, 12, nil, "", false)
	return base64.StdEncoding.EncodeToString(payload)
}

func buildClaudeSignaturePayload(t *testing.T, channelID uint64, field2 *uint64, modelText string, includeField7 bool) []byte {
	t.Helper()

	channelBlock := []byte{}
	channelBlock = protowire.AppendTag(channelBlock, 1, protowire.VarintType)
	channelBlock = protowire.AppendVarint(channelBlock, channelID)
	if field2 != nil {
		channelBlock = protowire.AppendTag(channelBlock, 2, protowire.VarintType)
		channelBlock = protowire.AppendVarint(channelBlock, *field2)
	}
	if modelText != "" {
		channelBlock = protowire.AppendTag(channelBlock, 6, protowire.BytesType)
		channelBlock = protowire.AppendString(channelBlock, modelText)
	}
	if includeField7 {
		channelBlock = protowire.AppendTag(channelBlock, 7, protowire.VarintType)
		channelBlock = protowire.AppendVarint(channelBlock, 0)
	}

	container := []byte{}
	container = protowire.AppendTag(container, 1, protowire.BytesType)
	container = protowire.AppendBytes(container, channelBlock)
	container = protowire.AppendTag(container, 2, protowire.BytesType)
	container = protowire.AppendBytes(container, bytes.Repeat([]byte{0x11}, 12))
	container = protowire.AppendTag(container, 3, protowire.BytesType)
	container = protowire.AppendBytes(container, bytes.Repeat([]byte{0x22}, 12))
	container = protowire.AppendTag(container, 4, protowire.BytesType)
	container = protowire.AppendBytes(container, bytes.Repeat([]byte{0x33}, 48))

	payload := []byte{}
	payload = protowire.AppendTag(payload, 2, protowire.BytesType)
	payload = protowire.AppendBytes(payload, container)
	payload = protowire.AppendTag(payload, 3, protowire.VarintType)
	payload = protowire.AppendVarint(payload, 1)
	return payload
}

func uint64Ptr(v uint64) *uint64 {
	return &v
}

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

func TestConvertClaudeRequestToAntigravity_StripsClaudeCodeAttribution(t *testing.T) {
	inputJSON := []byte(`{
		"model": "claude-sonnet-4-5",
		"messages": [{"role": "user", "content": [{"type": "text", "text": "Hello"}]}],
		"system": [
			{"type": "text", "text": "x-anthropic-billing-header: cc_version=2.1.63.abc; cc_entrypoint=cli; cch=12345;"},
			{"type": "text", "text": "Antigravity system prompt"}
		]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5", inputJSON, false)
	outputStr := string(output)

	parts := ojson.Get(outputStr, "request.systemInstruction.parts").Array()
	if len(parts) != 1 {
		t.Fatalf("Expected 1 system part after attribution strip, got %d: %s", len(parts), ojson.Get(outputStr, "request.systemInstruction.parts").Raw)
	}
	if got := parts[0].Get("text").String(); got != "Antigravity system prompt" {
		t.Fatalf("Unexpected system part: %q", got)
	}
}

func TestConvertClaudeRequestToAntigravity_ConvertsMessageSystemRoleToUserContent(t *testing.T) {
	inputJSON := []byte(`{
		"model": "gemini-3.5-flash",
		"system": [{"type": "text", "text": "Top-level rules"}],
		"messages": [
			{"role": "user", "content": [{"type": "text", "text": "Hello"}]},
			{"role": "system", "content": "String mid-conversation rule"},
			{"role": "system", "content": [{"type": "text", "text": "Array mid-conversation rule"}]}
		]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("gemini-3-flash-agent", inputJSON, false)
	outputStr := string(output)

	if systemContent := ojson.Get(outputStr, `request.contents.#(role=="system")`); systemContent.Exists() {
		t.Fatalf("system role should not be emitted in request.contents: %s", systemContent.Raw)
	}

	contents := ojson.Get(outputStr, "request.contents").Array()
	if len(contents) != 1 {
		t.Fatalf("Expected consecutive user and message-level system turns to be merged into a single user turn, got %d: %s", len(contents), ojson.Get(outputStr, "request.contents").Raw)
	}
	if got := contents[0].Get("role").String(); got != "user" {
		t.Fatalf("Expected first content role user, got %q", got)
	}
	parts := contents[0].Get("parts").Array()
	if len(parts) != 3 {
		t.Fatalf("Expected 3 parts in merged user content, got %d: %s", len(parts), contents[0].Get("parts").Raw)
	}
	if got := parts[0].Get("text").String(); got != "Hello" {
		t.Fatalf("Unexpected initial user prompt text: %q", got)
	}
	if got := parts[1].Get("text").String(); got != "<system-reminder>\nString mid-conversation rule\n</system-reminder>" {
		t.Fatalf("Unexpected string message-level system content text: %q", got)
	}
	if got := parts[2].Get("text").String(); got != "<system-reminder>\nArray mid-conversation rule\n</system-reminder>" {
		t.Fatalf("Unexpected array message-level system content text: %q", got)
	}

	systemInstructionParts := ojson.Get(outputStr, "request.systemInstruction.parts").Array()
	if len(systemInstructionParts) != 1 {
		t.Fatalf("Expected only top-level system parts, got %d: %s", len(systemInstructionParts), ojson.Get(outputStr, "request.systemInstruction.parts").Raw)
	}
	if got := systemInstructionParts[0].Get("text").String(); got != "Top-level rules" {
		t.Fatalf("Unexpected first system part: %q", got)
	}
}

func TestConvertClaudeRequestToAntigravity_MessageLevelDeveloperInstructionsBecomeMergedUserReminder(t *testing.T) {
	inputJSON := []byte(`{
		"model": "gemini-3.5-flash",
		"system": "Top-level rules",
		"messages": [
			{"role": "user", "content": [{"type": "text", "text": "Hello"}]},
			{"role": "developer", "content": "String mid-conversation developer rule"},
			{"role": "developer", "content": [{"type": "text", "text": "Array mid-conversation developer rule"}]}
		]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("gemini-3.5-flash", inputJSON, false)
	outputStr := string(output)

	if devContent := ojson.Get(outputStr, `request.contents.#(role=="developer")`); devContent.Exists() {
		t.Fatalf("developer role should not be emitted in request.contents: %s", devContent.Raw)
	}

	contents := ojson.Get(outputStr, "request.contents").Array()
	if len(contents) != 1 {
		t.Fatalf("Expected consecutive user and developer turns to be merged into a single user turn, got %d: %s", len(contents), ojson.Get(outputStr, "request.contents").Raw)
	}
	if got := contents[0].Get("role").String(); got != "user" {
		t.Fatalf("Expected first content role user, got %q", got)
	}
	parts := contents[0].Get("parts").Array()
	if len(parts) != 3 {
		t.Fatalf("Expected 3 parts in merged user content, got %d: %s", len(parts), contents[0].Get("parts").Raw)
	}
	if got := parts[0].Get("text").String(); got != "Hello" {
		t.Fatalf("Unexpected initial user prompt text: %q", got)
	}
	if got := parts[1].Get("text").String(); got != "<system-reminder>\nString mid-conversation developer rule\n</system-reminder>" {
		t.Fatalf("Unexpected string developer content text: %q", got)
	}
	if got := parts[2].Get("text").String(); got != "<system-reminder>\nArray mid-conversation developer rule\n</system-reminder>" {
		t.Fatalf("Unexpected array developer content text: %q", got)
	}

	systemInstructionParts := ojson.Get(outputStr, "request.systemInstruction.parts").Array()
	if len(systemInstructionParts) != 1 {
		t.Fatalf("Expected only top-level system parts, got %d: %s", len(systemInstructionParts), ojson.Get(outputStr, "request.systemInstruction.parts").Raw)
	}
	if got := systemInstructionParts[0].Get("text").String(); got != "Top-level rules" {
		t.Fatalf("Unexpected first system part: %q", got)
	}
}

func TestConvertClaudeRequestToAntigravity_PreservesToolPairingWithInterveningSystemMessage(t *testing.T) {
	inputJSON := []byte(`{
		"model": "gemini-3.5-flash",
		"messages": [
			{
				"role": "user",
				"content": [{"type": "text", "text": "Run two tools"}]
			},
			{
				"role": "assistant",
				"content": [
					{"type": "tool_use", "id": "toolu_1", "name": "tool_one", "input": {"a": 1}},
					{"type": "tool_use", "id": "toolu_2", "name": "tool_two", "input": {"b": 2}}
				]
			},
			{
				"role": "system",
				"content": "Context reminder between tool_use and tool_result"
			},
			{
				"role": "user",
				"content": [
					{"type": "tool_result", "tool_use_id": "toolu_2", "content": "result 2"},
					{"type": "tool_result", "tool_use_id": "toolu_1", "content": "result 1"}
				]
			}
		]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("gemini-3.5-flash", inputJSON, false)

	if errPairing := internalsignature.ValidateGeminiFunctionCallPairing(output); errPairing != nil {
		t.Fatalf("ValidateGeminiFunctionCallPairing failed: %v\noutput: %s", errPairing, output)
	}

	contents := ojson.GetBytesNoCopy(output, "request.contents").Array()
	if len(contents) != 3 {
		t.Fatalf("expected 3 merged contents (user, model, user), got %d: %s", len(contents), output)
	}

	// First turn: user
	if contents[0].Get("role").String() != "user" {
		t.Fatalf("expected turn 0 role user, got %s", contents[0].Get("role").String())
	}
	// Second turn: model (2 function calls)
	if contents[1].Get("role").String() != "model" {
		t.Fatalf("expected turn 1 role model, got %s", contents[1].Get("role").String())
	}
	// Third turn: user (1 system reminder + 2 aligned function responses)
	if contents[2].Get("role").String() != "user" {
		t.Fatalf("expected turn 2 role user, got %s", contents[2].Get("role").String())
	}

	// Verify response ordering matches call ordering
	parts := contents[2].Get("parts").Array()
	var respIDs []string
	for _, p := range parts {
		if id := p.Get("functionResponse.id").String(); id != "" {
			respIDs = append(respIDs, id)
		}
	}
	if len(respIDs) != 2 {
		t.Fatalf("expected 2 responses, got %v", respIDs)
	}
}

func TestConvertClaudeRequestToAntigravity_MapsTypedWebSearchToIndependentSearchRequest(t *testing.T) {
	registry.GetGlobalRegistry().RegisterClient("test-antigravity-claude-websearch", "antigravity", []*registry.ModelInfo{
		{ID: "gemini-3.1-flash-lite", SupportsWebSearch: true},
	})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient("test-antigravity-claude-websearch") })

	inputJSON := []byte(`{
		"model": "gemini-3.1-flash-lite",
		"messages": [{"role": "user", "content": "北京天气 2026-06-12"}],
		"tools": [{"type": "web_search_20250305", "name": "web_search", "max_uses": 8, "allowed_domains": ["www.baidu.com", "weather.com.cn"]}]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("gemini-3.1-flash-lite", inputJSON, true)
	if got := ojson.GetBytesNoCopy(output, "requestType").String(); got != "web_search" {
		t.Fatalf("requestType = %q, want web_search: %s", got, output)
	}
	if got := ojson.GetBytesNoCopy(output, "request.contents.0.parts.0.text").String(); got != "北京天气 2026-06-12" {
		t.Fatalf("search query = %q, want original user query: %s", got, output)
	}
	if got := ojson.GetBytesNoCopy(output, "request.systemInstruction.parts.0.text").String(); got != antigravityWebSearchSystemInstruction {
		t.Fatalf("unexpected search system instruction: %q", got)
	}
	if got := ojson.GetBytesNoCopy(output, "request.tools.0.googleSearch.enhancedContent.imageSearch.maxResultCount").Int(); got != 8 {
		t.Fatalf("image search maxResultCount = %d, want 8: %s", got, output)
	}
	if got := ojson.GetBytesNoCopy(output, "request.tools.0.googleSearch.includedDomains.0").String(); got != "www.baidu.com" {
		t.Fatalf("includedDomains.0 = %q, want www.baidu.com: %s", got, output)
	}
	if got := ojson.GetBytesNoCopy(output, "request.tools.0.googleSearch.includedDomains.1").String(); got != "weather.com.cn" {
		t.Fatalf("includedDomains.1 = %q, want weather.com.cn: %s", got, output)
	}
	if got := ojson.GetBytesNoCopy(output, "request.generationConfig.candidateCount").Int(); got != 1 {
		t.Fatalf("candidateCount = %d, want 1: %s", got, output)
	}
}

func TestConvertClaudeRequestToAntigravity_UsesDefaultWebSearchMaxResultCountWithoutMaxUses(t *testing.T) {
	registry.GetGlobalRegistry().RegisterClient("test-antigravity-claude-websearch-default-max", "antigravity", []*registry.ModelInfo{
		{ID: "gemini-3.1-flash-lite", SupportsWebSearch: true},
	})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient("test-antigravity-claude-websearch-default-max") })

	inputJSON := []byte(`{
		"model": "gemini-3.1-flash-lite",
		"messages": [{"role": "user", "content": "北京天气 2026-06-12"}],
		"tools": [{"type": "web_search_20250305", "name": "web_search"}]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("gemini-3.1-flash-lite", inputJSON, true)
	if got := ojson.GetBytesNoCopy(output, "request.tools.0.googleSearch.enhancedContent.imageSearch.maxResultCount").Int(); got != 5 {
		t.Fatalf("image search maxResultCount = %d, want default 5: %s", got, output)
	}
}

func TestConvertClaudeRequestToAntigravity_DoesNotMapTypedWebSearchWhenMixedWithCustomTools(t *testing.T) {
	registry.GetGlobalRegistry().RegisterClient("test-antigravity-claude-websearch-mixed", "antigravity", []*registry.ModelInfo{
		{ID: "gemini-3.1-flash-lite", SupportsWebSearch: true},
	})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient("test-antigravity-claude-websearch-mixed") })

	inputJSON := []byte(`{
		"model": "gemini-3.1-flash-lite",
		"messages": [{"role": "user", "content": "Search current weather"}],
		"tools": [
			{"type": "web_search_20250305", "name": "web_search", "max_uses": 8},
			{"name": "lookup", "description": "Lookup local data", "input_schema": {"type": "object", "properties": {}}}
		]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("gemini-3.1-flash-lite", inputJSON, true)
	if got := ojson.GetBytesNoCopy(output, "requestType").String(); got == "web_search" {
		t.Fatalf("mixed tools should not become independent web_search request: %s", output)
	}
	if got := ojson.GetBytesNoCopy(output, "request.tools.#(googleSearch)").Raw; got != "" {
		t.Fatalf("mixed tools should not inject native googleSearch into chat request: %s", output)
	}
	if got := ojson.GetBytesNoCopy(output, `request.tools.#.functionDeclarations.#(name=="lookup")`).Raw; got == "" {
		t.Fatalf("custom tool declaration should be preserved: %s", output)
	}
}

func TestConvertClaudeRequestToAntigravity_DoesNotMapTypedWebSearchForUnsupportedRouteModel(t *testing.T) {
	registry.GetGlobalRegistry().RegisterClient("test-antigravity-claude-websearch-route", "antigravity", []*registry.ModelInfo{
		{ID: "gemini-3.5-flash"},
		{ID: "gemini-3.1-flash-lite", SupportsWebSearch: true},
	})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient("test-antigravity-claude-websearch-route") })

	inputJSON := []byte(`{
		"model": "gemini-3.5-flash",
		"messages": [{"role": "user", "content": "Perform a web search"}],
		"tools": [{"type": "web_search_20250305", "name": "web_search", "max_uses": 8}]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("gemini-3.5-flash", inputJSON, true)
	if got := ojson.GetBytesNoCopy(output, "model").String(); got != "gemini-3.5-flash" {
		t.Fatalf("web search request model = %q, want original route model: %s", got, output)
	}
	if got := ojson.GetBytesNoCopy(output, "request.tools.#(googleSearch)").Raw; got != "" {
		t.Fatalf("typed web_search should not become native googleSearch for unsupported route model: %s", output)
	}
}

func TestConvertClaudeRequestToAntigravity_DoesNotMapTypedWebSearchForFlashAgentWithoutCapability(t *testing.T) {
	registry.GetGlobalRegistry().RegisterClient("test-antigravity-claude-websearch-flash-agent", "antigravity", []*registry.ModelInfo{
		{ID: "gemini-3-flash-agent"},
		{ID: "gemini-3.1-flash-lite", SupportsWebSearch: true},
	})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient("test-antigravity-claude-websearch-flash-agent") })

	inputJSON := []byte(`{
		"model": "gemini-3-flash-agent",
		"messages": [{"role": "user", "content": "Perform a web search"}],
		"tools": [{"type": "web_search_20250305", "name": "web_search", "max_uses": 8}]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("gemini-3-flash-agent", inputJSON, true)
	if got := ojson.GetBytesNoCopy(output, "model").String(); got != "gemini-3-flash-agent" {
		t.Fatalf("web search request model = %q, want original route model: %s", got, output)
	}
	if got := ojson.GetBytesNoCopy(output, "request.tools.#(googleSearch)").Raw; got != "" {
		t.Fatalf("typed web_search should not become native googleSearch for flash-agent without capability: %s", output)
	}
}

func TestConvertClaudeRequestToAntigravity_DoesNotMapTypedWebSearchForOtherModels(t *testing.T) {
	inputJSON := []byte(`{
		"model": "claude-sonnet-4-6",
		"messages": [{"role": "user", "content": "Search current weather"}],
		"tools": [{"type": "web_search_20250305", "name": "web_search", "max_uses": 8}]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("claude-sonnet-4-6", inputJSON, true)
	if got := ojson.GetBytesNoCopy(output, "request.tools.#(googleSearch)").Raw; got != "" {
		t.Fatalf("model without Antigravity web search capability should not get native googleSearch: %s", output)
	}
}

func testNonAnthropicRawSignature(t *testing.T) string {
	t.Helper()

	payload := bytes.Repeat([]byte{0x34}, 48)
	signature := base64.StdEncoding.EncodeToString(payload)
	if len(signature) < cache.MinValidSignatureLen {
		t.Fatalf("test signature too short: %d", len(signature))
	}
	return signature
}

func testGeminiRawSignature(t *testing.T) string {
	t.Helper()

	payload := append([]byte{0x0A}, bytes.Repeat([]byte{0x56}, 48)...)
	signature := base64.StdEncoding.EncodeToString(payload)
	if len(signature) < cache.MinValidSignatureLen {
		t.Fatalf("test signature too short: %d", len(signature))
	}
	return signature
}

func testGeminiEPrefixSignature(t *testing.T) string {
	t.Helper()

	inner := []byte{}
	inner = protowire.AppendTag(inner, 1, protowire.BytesType)
	inner = protowire.AppendBytes(inner, []byte{0x01, 0x0c, 0x39, 0xd6, 0xc7, 0x34})

	payload := []byte{}
	payload = protowire.AppendTag(payload, 2, protowire.BytesType)
	payload = protowire.AppendBytes(payload, inner)
	signature := base64.StdEncoding.EncodeToString(payload)
	if !strings.HasPrefix(signature, "E") {
		t.Fatalf("test signature should start with E, got %q", signature[:1])
	}
	return signature
}

func TestConvertClaudeRequestToAntigravity_ReattachesDetachedGeminiSignature(t *testing.T) {
	geminiSig := testGeminiEPrefixSignature(t)
	inputJSON := []byte(`{
		"model":"gemini-3.6-flash-high",
		"messages":[{"role":"assistant","content":[
			{"type":"text","text":"visible answer"},
			{"type":"thinking","thinking":"","signature":"` + geminiSig + `"}
		]}]
	}`)
	output, _ := ConvertClaudeRequestToAntigravity("gemini-3.6-flash-high", inputJSON, true)
	parts := ojson.GetBytesNoCopy(output, "request.contents.0.parts").Array()
	if len(parts) != 1 {
		t.Fatalf("parts = %d, want one native text part; output=%s", len(parts), output)
	}
	if got := parts[0].Get("text").String(); got != "visible answer" {
		t.Fatalf("text = %q; output=%s", got, output)
	}
	if got := parts[0].Get("thoughtSignature").String(); got != geminiSig {
		t.Fatalf("signature = %q, want detached Gemini signature; output=%s", got, output)
	}
}

func TestConvertClaudeRequestToAntigravity_ReattachesLeadingDetachedGeminiSignature(t *testing.T) {
	geminiSig := testGeminiEPrefixSignature(t)
	inputJSON := []byte(`{
		"model":"gemini-3.6-flash-high",
		"messages":[{"role":"assistant","content":[
			{"type":"thinking","thinking":"","signature":"` + geminiSig + `"},
			{"type":"text","text":"visible answer"}
		]}]
	}`)
	output, _ := ConvertClaudeRequestToAntigravity("gemini-3.6-flash-high", inputJSON, true)
	if got := ojson.GetBytesNoCopy(output, "request.contents.0.parts.0.thoughtSignature").String(); got != geminiSig {
		t.Fatalf("leading detached signature = %q, want %q; output=%s", got, geminiSig, output)
	}
}

func TestConvertClaudeRequestToAntigravity_DropsLegacyRawCarrierFromUserMessage(t *testing.T) {
	geminiSig := testGeminiEPrefixSignature(t)
	inputJSON := []byte(`{"model":"gemini-3.6-flash-high","messages":[{"role":"user","content":[{"type":"thinking","thinking":"","signature":"` + geminiSig + `"},{"type":"text","text":"user text"}]}]}`)
	filtered := StripInvalidGeminiSignatureThinkingBlocks(inputJSON)
	output, _ := ConvertClaudeRequestToAntigravity("gemini-3.6-flash-high", filtered, true)
	parts := ojson.GetBytesNoCopy(output, "request.contents.0.parts").Array()
	if len(parts) != 1 || parts[0].Get("text").String() != "user text" || parts[0].Get("thoughtSignature").Exists() {
		t.Fatalf("user legacy carrier reached Gemini after filtering: %s", output)
	}

	directOutput, _ := ConvertClaudeRequestToAntigravity("gemini-3.6-flash-high", inputJSON, true)
	directParts := ojson.GetBytesNoCopy(directOutput, "request.contents.0.parts").Array()
	if len(directParts) != 1 || directParts[0].Get("text").String() != "user text" || directParts[0].Get("thoughtSignature").Exists() {
		t.Fatalf("user legacy carrier reached Gemini without prefilter: %s", directOutput)
	}
}

func TestConvertClaudeRequestToAntigravity_DistributesConsecutiveTrailingGeminiCarriers(t *testing.T) {
	sig1 := testGeminiEPrefixSignature(t)
	sig2 := differentClaudeGeminiSignature(t)
	inputJSON := []byte(`{
		"model":"gemini-3.6-flash-high",
		"messages":[{"role":"assistant","content":[
			{"type":"text","text":"first"},
			{"type":"text","text":"second"},
			{"type":"thinking","thinking":"","signature":"` + sig1 + `"},
			{"type":"thinking","thinking":"","signature":"` + sig2 + `"}
		]}]
	}`)
	output, _ := ConvertClaudeRequestToAntigravity("gemini-3.6-flash-high", inputJSON, true)
	parts := ojson.GetBytesNoCopy(output, "request.contents.0.parts").Array()
	if len(parts) != 3 {
		t.Fatalf("parts = %d, want two text parts + detached carrier; output=%s", len(parts), output)
	}
	if got := parts[1].Get("thoughtSignature").String(); got != sig1 {
		t.Fatalf("latest semantic text signature = %q, want %q; output=%s", got, sig1, output)
	}
	if got := parts[2].Get("thoughtSignature").String(); got != sig2 || !parts[2].Get("text").Exists() || parts[2].Get("text").String() != "" {
		t.Fatalf("second carrier malformed: %s; output=%s", parts[2].Raw, output)
	}
	if got := parts[0].Get("thoughtSignature").String(); got != "" {
		t.Fatalf("second carrier must not search past the nearest semantic part, got %q; output=%s", got, output)
	}
}

func TestConvertClaudeRequestToAntigravity_PreservesConsecutiveLeadingGeminiCarriers(t *testing.T) {
	sig1 := testGeminiEPrefixSignature(t)
	sig2 := differentClaudeGeminiSignature(t)
	inputJSON := []byte(`{
		"model":"gemini-3.6-flash-high",
		"messages":[{"role":"assistant","content":[
			{"type":"thinking","thinking":"","signature":"` + sig1 + `"},
			{"type":"thinking","thinking":"","signature":"` + sig2 + `"},
			{"type":"tool_use","id":"tool-1","name":"run_command","input":{"command":"true"}}
		]}]
	}`)
	output, _ := ConvertClaudeRequestToAntigravity("gemini-3.6-flash-high", inputJSON, true)
	parts := ojson.GetBytesNoCopy(output, "request.contents.0.parts").Array()
	if len(parts) != 2 {
		t.Fatalf("parts = %d, want carrier + signed tool; output=%s", len(parts), output)
	}
	if parts[0].Get("thoughtSignature").String() != sig1 || !parts[0].Get("text").Exists() || parts[0].Get("text").String() != "" {
		t.Fatalf("leading carrier malformed: %s; output=%s", parts[0].Raw, output)
	}
	if !parts[1].Get("functionCall").Exists() || parts[1].Get("thoughtSignature").String() != sig2 {
		t.Fatalf("signed tool malformed: %s; output=%s", parts[1].Raw, output)
	}
}

func TestConvertClaudeRequestToAntigravity_DirectToolSignatureWinsOverLeadingCarrier(t *testing.T) {
	prefixSig := testGeminiEPrefixSignature(t)
	directSig := differentClaudeGeminiSignature(t)
	inputJSON := []byte(`{
		"model":"gemini-3.6-flash-high",
		"messages":[{"role":"assistant","content":[
			{"type":"thinking","thinking":"","signature":"` + prefixSig + `"},
			{"type":"tool_use","id":"tool-1","name":"run_command","input":{"command":"true"},"signature":"` + directSig + `"}
		]}]
	}`)
	output, _ := ConvertClaudeRequestToAntigravity("gemini-3.6-flash-high", inputJSON, true)
	parts := ojson.GetBytesNoCopy(output, "request.contents.0.parts").Array()
	if len(parts) != 2 {
		t.Fatalf("parts = %d, want carrier + directly signed tool; output=%s", len(parts), output)
	}
	if parts[0].Get("thoughtSignature").String() != prefixSig || !parts[0].Get("text").Exists() || parts[0].Get("text").String() != "" {
		t.Fatalf("prefix carrier malformed: %s; output=%s", parts[0].Raw, output)
	}
	if !parts[1].Get("functionCall").Exists() || parts[1].Get("thoughtSignature").String() != directSig {
		t.Fatalf("direct tool signature was overwritten: %s; output=%s", parts[1].Raw, output)
	}
}

func TestConvertClaudeRequestToAntigravity_PreservesCarrierBetweenDirectlySignedParallelTools(t *testing.T) {
	sig1 := testGeminiEPrefixSignature(t)
	sig2 := differentClaudeGeminiSignature(t)
	rawSig3, errDecode := base64.StdEncoding.DecodeString(sig1)
	if errDecode != nil {
		t.Fatal(errDecode)
	}
	rawSig3[len(rawSig3)-1] ^= 2
	sig3 := base64.StdEncoding.EncodeToString(rawSig3)
	inputJSON := []byte(`{
		"model":"gemini-3.6-flash-high",
		"messages":[{"role":"assistant","content":[
			{"type":"tool_use","id":"tool-1","name":"run_command","input":{"command":"one"},"signature":"` + sig1 + `"},
			{"type":"thinking","thinking":"","signature":"` + sig2 + `"},
			{"type":"tool_use","id":"tool-2","name":"run_command","input":{"command":"two"},"signature":"` + sig3 + `"}
		]}]
	}`)
	output, _ := ConvertClaudeRequestToAntigravity("gemini-3.6-flash-high", inputJSON, true)
	parts := ojson.GetBytesNoCopy(output, "request.contents.0.parts").Array()
	if len(parts) != 3 {
		t.Fatalf("parts = %d, want tool + carrier + tool; output=%s", len(parts), output)
	}
	if parts[0].Get("functionCall.id").String() != "tool-1" || parts[0].Get("thoughtSignature").String() != sig1 {
		t.Fatalf("first tool malformed: %s; output=%s", parts[0].Raw, output)
	}
	if parts[1].Get("thoughtSignature").String() != sig2 || !parts[1].Get("text").Exists() || parts[1].Get("text").String() != "" {
		t.Fatalf("middle carrier malformed: %s; output=%s", parts[1].Raw, output)
	}
	if parts[2].Get("functionCall.id").String() != "tool-2" || parts[2].Get("thoughtSignature").String() != sig3 {
		t.Fatalf("second tool malformed: %s; output=%s", parts[2].Raw, output)
	}
}

func TestConvertClaudeRequestToAntigravity_PreservesCarrierOnlyAssistantMessage(t *testing.T) {
	sig1 := testGeminiEPrefixSignature(t)
	sig2 := differentClaudeGeminiSignature(t)
	for _, tc := range []struct {
		name       string
		content    string
		signatures []string
	}{
		{name: "single", content: `[{"type":"thinking","thinking":"","signature":"` + sig1 + `"}]`, signatures: []string{sig1}},
		{name: "multiple", content: `[{"type":"thinking","thinking":"","signature":"` + sig1 + `"},{"type":"thinking","thinking":"","signature":"` + sig2 + `"}]`, signatures: []string{sig1, sig2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inputJSON := []byte(`{"model":"gemini-3.6-flash-high","messages":[{"role":"assistant","content":` + tc.content + `}]}`)
			output, _ := ConvertClaudeRequestToAntigravity("gemini-3.6-flash-high", inputJSON, true)
			parts := ojson.GetBytesNoCopy(output, "request.contents.0.parts").Array()
			if len(parts) != len(tc.signatures) {
				t.Fatalf("parts = %d, want %d carriers; output=%s", len(parts), len(tc.signatures), output)
			}
			for i, signature := range tc.signatures {
				if parts[i].Get("thoughtSignature").String() != signature || !parts[i].Get("text").Exists() || parts[i].Get("text").String() != "" {
					t.Fatalf("carrier %d malformed: %s; output=%s", i, parts[i].Raw, output)
				}
			}
		})
	}
}

func TestConvertClaudeRequestToAntigravity_PreservesConsecutiveLeadingGeminiCarriersBeforeText(t *testing.T) {
	sig1 := testGeminiEPrefixSignature(t)
	sig2 := differentClaudeGeminiSignature(t)
	inputJSON := []byte(`{
		"model":"gemini-3.6-flash-high",
		"messages":[{"role":"assistant","content":[
			{"type":"thinking","thinking":"","signature":"` + sig1 + `"},
			{"type":"thinking","thinking":"","signature":"` + sig2 + `"},
			{"type":"text","text":"visible"}
		]}]
	}`)
	output, _ := ConvertClaudeRequestToAntigravity("gemini-3.6-flash-high", inputJSON, true)
	parts := ojson.GetBytesNoCopy(output, "request.contents.0.parts").Array()
	if len(parts) != 2 {
		t.Fatalf("parts = %d, want carrier + signed text; output=%s", len(parts), output)
	}
	if parts[0].Get("thoughtSignature").String() != sig1 || !parts[0].Get("text").Exists() || parts[0].Get("text").String() != "" {
		t.Fatalf("leading carrier order malformed: %s; output=%s", parts[0].Raw, output)
	}
	if parts[1].Get("text").String() != "visible" || parts[1].Get("thoughtSignature").String() != sig2 {
		t.Fatalf("signed text malformed: %s; output=%s", parts[1].Raw, output)
	}
}

func TestConvertClaudeRequestToAntigravity_PreservesTrailingCarrierAfterSignedTool(t *testing.T) {
	sig1 := testGeminiEPrefixSignature(t)
	sig2 := differentClaudeGeminiSignature(t)
	inputJSON := []byte(`{
		"model":"gemini-3.6-flash-high",
		"messages":[{"role":"assistant","content":[
			{"type":"thinking","thinking":"","signature":"` + sig1 + `"},
			{"type":"tool_use","id":"tool-1","name":"run_command","input":{"command":"true"}},
			{"type":"thinking","thinking":"","signature":"` + sig2 + `"}
		]}]
	}`)
	output, _ := ConvertClaudeRequestToAntigravity("gemini-3.6-flash-high", inputJSON, true)
	parts := ojson.GetBytesNoCopy(output, "request.contents.0.parts").Array()
	if len(parts) != 2 {
		t.Fatalf("parts = %d, want signed tool + trailing carrier; output=%s", len(parts), output)
	}
	if !parts[0].Get("functionCall").Exists() || parts[0].Get("thoughtSignature").String() != sig1 {
		t.Fatalf("signed tool was reordered: %s; output=%s", parts[0].Raw, output)
	}
	if parts[1].Get("thoughtSignature").String() != sig2 || !parts[1].Get("text").Exists() || parts[1].Get("text").String() != "" {
		t.Fatalf("trailing carrier malformed: %s; output=%s", parts[1].Raw, output)
	}
}

func TestConvertClaudeRequestToAntigravity_DetachedToolCarrierTargetsFollowingTool(t *testing.T) {
	geminiSig := testGeminiEPrefixSignature(t)
	inputJSON := []byte(`{
		"model":"gemini-3.6-flash-high",
		"messages":[{"role":"assistant","content":[
			{"type":"text","text":"preface"},
			{"type":"thinking","thinking":"","signature":"` + geminiSig + `"},
			{"type":"tool_use","id":"claude-id","name":"run_command","input":{"command":"true"}}
		]}]
	}`)
	output, _ := ConvertClaudeRequestToAntigravity("gemini-3.6-flash-high", inputJSON, true)
	if got := ojson.GetBytesNoCopy(output, "request.contents.0.parts.0.thoughtSignature").String(); got != "" {
		t.Fatalf("detached tool signature attached backward to text: %q; output=%s", got, output)
	}
	if got := ojson.GetBytesNoCopy(output, "request.contents.0.parts.1.thoughtSignature").String(); got != geminiSig {
		t.Fatalf("tool signature = %q, want %q; output=%s", got, geminiSig, output)
	}
}

func TestConvertClaudeRequestToAntigravity_GeminiThinkingSignatureTargetsFollowingText(t *testing.T) {
	geminiSig := testGeminiEPrefixSignature(t)
	inputJSON := []byte(`{
		"model":"gemini-3.6-flash-high",
		"messages":[{"role":"assistant","content":[
			{"type":"thinking","thinking":"hidden thought","signature":"` + geminiSig + `"},
			{"type":"text","text":"visible answer"}
		]}]
	}`)
	output, _ := ConvertClaudeRequestToAntigravity("gemini-3.6-flash-high", inputJSON, true)
	if got := ojson.GetBytesNoCopy(output, "request.contents.0.parts.0.thoughtSignature").String(); got != "" {
		t.Fatalf("Gemini signature remained on thought part: %q; output=%s", got, output)
	}
	if got := ojson.GetBytesNoCopy(output, "request.contents.0.parts.1.thoughtSignature").String(); got != geminiSig {
		t.Fatalf("visible signature = %q, want %q; output=%s", got, geminiSig, output)
	}
}

func TestConvertClaudeRequestToAntigravity_LeadingCarrierDoesNotCrossSignedThinking(t *testing.T) {
	signature1 := testGeminiEPrefixSignature(t)
	signature2 := differentClaudeGeminiSignature(t)
	leading := encodeGeminiClaudeCarrierSignature(signature1, geminiClaudeCarrierNext, geminiClaudeCarrierAny)
	signedThought := encodeGeminiClaudeCarrierSignature(signature2, geminiClaudeCarrierStandalone, geminiClaudeCarrierText)
	inputJSON := []byte(`{"model":"gemini-3.6-flash-high","messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"` + leading + `"},{"type":"thinking","thinking":"reason","signature":"` + signedThought + `"},{"type":"text","text":"answer"}]}]}`)
	inputJSON = StripInvalidGeminiSignatureThinkingBlocks(inputJSON)
	output, _ := ConvertClaudeRequestToAntigravity("gemini-3.6-flash-high", inputJSON, true)
	parts := ojson.GetBytesNoCopy(output, "request.contents.0.parts").Array()
	if len(parts) != 3 || parts[0].Get("text").String() != "reason" || !parts[0].Get("thought").Bool() || parts[0].Get("thoughtSignature").String() != signature2 || !parts[1].Get("text").Exists() || parts[1].Get("text").String() != "" || parts[1].Get("thoughtSignature").String() != signature1 || parts[2].Get("text").String() != "answer" || parts[2].Get("thoughtSignature").String() != "" {
		t.Fatalf("leading carrier crossed signed thinking: %s", output)
	}
}

func TestConvertClaudeRequestToAntigravity_DropsMismatchedMarkedNonEmptyCarrier(t *testing.T) {
	geminiSig := testGeminiEPrefixSignature(t)
	for _, content := range []string{
		`[{"type":"thinking","thinking":"hidden","signature":"` + encodeGeminiClaudeCarrierSignature(geminiSig, geminiClaudeCarrierNext, geminiClaudeCarrierFunction) + `"},{"type":"text","text":"visible"}]`,
		`[{"type":"thinking","thinking":"hidden","signature":"` + encodeGeminiClaudeCarrierSignature(geminiSig, geminiClaudeCarrierStandalone, geminiClaudeCarrierFunction) + `"}]`,
	} {
		inputJSON := []byte(`{"model":"gemini-3.6-flash-high","messages":[{"role":"assistant","content":` + content + `}]}`)
		output, _ := ConvertClaudeRequestToAntigravity("gemini-3.6-flash-high", inputJSON, true)
		if strings.Contains(string(output), geminiSig) || strings.Contains(string(output), geminiClaudeCarrierPrefix) {
			t.Fatalf("mismatched marked carrier reached Gemini wire: %s", output)
		}
	}
}

func TestConvertClaudeRequestToAntigravity_GeminiThoughtTextWithFollowingPreviousCarrierRoundTrip(t *testing.T) {
	validSignature := testGeminiEPrefixSignature(t)
	validCarrier := encodeGeminiClaudeCarrierSignature(validSignature, geminiClaudeCarrierPrevious, geminiClaudeCarrierText)
	inputJSON := []byte(`{"model":"gemini-3.1-pro-preview","messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"let me think","signature":""},{"type":"text","text":"answer text"},{"type":"thinking","thinking":"","signature":"` + validCarrier + `"}]},{"role":"user","content":[{"type":"text","text":"continue"}]}]}`)

	inputJSON = StripInvalidGeminiSignatureThinkingBlocks(inputJSON)
	output, _ := ConvertClaudeRequestToAntigravity("gemini-3.1-pro-preview", inputJSON, false)

	parts := ojson.GetBytesNoCopy(output, "request.contents.0.parts").Array()
	if len(parts) != 2 {
		t.Fatalf("parts count = %d, want 2; output=%s", len(parts), output)
	}
	if !parts[0].Get("thought").Bool() || parts[0].Get("text").String() != "let me think" {
		t.Fatalf("part[0] is not thought text; got: %s", parts[0].Raw)
	}
	if parts[1].Get("text").String() != "answer text" || parts[1].Get("thoughtSignature").String() != validSignature {
		t.Fatalf("part[1] is not text with signature; got: %s", parts[1].Raw)
	}
}

func TestConvertClaudeRequestToAntigravity_GeminiThinkingSignatureTargetsFollowingTool(t *testing.T) {
	geminiSig := testGeminiEPrefixSignature(t)
	inputJSON := []byte(`{
		"model":"gemini-3.6-flash-high",
		"messages":[{"role":"assistant","content":[
			{"type":"thinking","thinking":"hidden thought","signature":"` + geminiSig + `"},
			{"type":"tool_use","id":"claude-id","name":"run_command","input":{"command":"true"}}
		]}]
	}`)
	output, _ := ConvertClaudeRequestToAntigravity("gemini-3.6-flash-high", inputJSON, true)
	parts := ojson.GetBytesNoCopy(output, "request.contents.0.parts").Array()
	if len(parts) != 2 || !parts[0].Get("thought").Bool() {
		t.Fatalf("thought/tool parts malformed: %s", output)
	}
	if got := parts[0].Get("thoughtSignature").String(); got != "" {
		t.Fatalf("signature remained on thought part: %q; output=%s", got, output)
	}
	if got := parts[1].Get("thoughtSignature").String(); got != geminiSig {
		t.Fatalf("tool signature = %q, want %q; output=%s", got, geminiSig, output)
	}
}

func TestConvertClaudeRequestToAntigravity_PreservesGeminiToolSignature(t *testing.T) {
	geminiSig := testGeminiEPrefixSignature(t)
	inputJSON := []byte(`{
		"model":"gemini-3.6-flash-high",
		"messages":[{"role":"assistant","content":[
			{"type":"thinking","thinking":"","signature":"` + geminiSig + `"},
			{"type":"tool_use","id":"claude-id","name":"run_command","input":{"command":"true"}
		]}]
	}`)
	output, _ := ConvertClaudeRequestToAntigravity("gemini-3.6-flash-high", inputJSON, true)
	if got := ojson.GetBytesNoCopy(output, "request.contents.0.parts.0.thoughtSignature").String(); got != geminiSig {
		t.Fatalf("tool signature = %q, want %q; output=%s", got, geminiSig, output)
	}
}

func TestConvertClaudeRequestToAntigravity_NativeParallelToolLeavesUnsignedSibling(t *testing.T) {
	geminiSig := testGeminiEPrefixSignature(t)
	inputJSON := []byte(`{
		"model":"gemini-3.6-flash-high",
		"messages":[{"role":"assistant","content":[
			{"type":"thinking","thinking":"","signature":"` + geminiSig + `"},
			{"type":"tool_use","id":"call-1","name":"Read","input":{"file_path":"/tmp/a"}},
			{"type":"tool_use","id":"call-2","name":"Read","input":{"file_path":"/tmp/b"}}
		]}]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("gemini-3.6-flash-high", inputJSON, true)
	parts := ojson.GetBytesNoCopy(output, "request.contents.0.parts").Array()
	if len(parts) != 2 {
		t.Fatalf("parts = %d, want 2 function calls; output=%s", len(parts), output)
	}
	if got := parts[0].Get("thoughtSignature").String(); got != geminiSig {
		t.Fatalf("first call signature = %q, want native signature; output=%s", got, output)
	}
	if signature := parts[1].Get("thoughtSignature"); signature.Exists() {
		t.Fatalf("native unsigned sibling should remain unsigned; output=%s", output)
	}
}

func TestConvertClaudeRequestToAntigravity_SyntheticParallelToolOnlyFirstGetsSentinel(t *testing.T) {
	inputJSON := []byte(`{
		"model":"gemini-3.6-flash-high",
		"messages":[{"role":"assistant","content":[
			{"type":"tool_use","id":"call-1","name":"Read","input":{"file_path":"/tmp/a"}},
			{"type":"tool_use","id":"call-2","name":"Read","input":{"file_path":"/tmp/b"}}
		]}]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("gemini-3.6-flash-high", inputJSON, true)
	parts := ojson.GetBytesNoCopy(output, "request.contents.0.parts").Array()
	if len(parts) != 2 {
		t.Fatalf("parts = %d, want 2 function calls; output=%s", len(parts), output)
	}
	if got := parts[0].Get("thoughtSignature").String(); got != "skip_thought_signature_validator" {
		t.Fatalf("first synthetic call signature = %q, want sentinel; output=%s", got, output)
	}
	if signature := parts[1].Get("thoughtSignature"); signature.Exists() {
		t.Fatalf("second synthetic sibling should remain unsigned; output=%s", output)
	}
}

func TestConvertClaudeRequestToAntigravity_BasicStructure(t *testing.T) {
	inputJSON := []byte(`{
		"model": "claude-3-5-sonnet-20240620",
		"messages": [
			{
				"role": "user",
				"content": [
					{"type": "text", "text": "Hello"}
				]
			}
		],
		"system": [
			{"type": "text", "text": "You are helpful"}
		]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5", inputJSON, false)
	outputStr := string(output)

	// Check model
	if ojson.Get(outputStr, "model").String() != "claude-sonnet-4-5" {
		t.Errorf("Expected model 'claude-sonnet-4-5', got '%s'", ojson.Get(outputStr, "model").String())
	}

	// Check contents exist
	contents := ojson.Get(outputStr, "request.contents")
	if !contents.Exists() || !contents.IsArray() {
		t.Error("request.contents should exist and be an array")
	}

	// Check role mapping (assistant -> model)
	firstContent := ojson.Get(outputStr, "request.contents.0")
	if firstContent.Get("role").String() != "user" {
		t.Errorf("Expected role 'user', got '%s'", firstContent.Get("role").String())
	}

	// Check systemInstruction
	sysInstruction := ojson.Get(outputStr, "request.systemInstruction")
	if !sysInstruction.Exists() {
		t.Error("systemInstruction should exist")
	}
	if sysInstruction.Get("parts.0.text").String() != "You are helpful" {
		t.Error("systemInstruction text mismatch")
	}
}

func TestConvertClaudeRequestToAntigravity_RoleMapping(t *testing.T) {
	inputJSON := []byte(`{
		"model": "claude-3-5-sonnet-20240620",
		"messages": [
			{"role": "user", "content": [{"type": "text", "text": "Hi"}]},
			{"role": "assistant", "content": [{"type": "text", "text": "Hello"}]}
		]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5", inputJSON, false)
	outputStr := string(output)

	// assistant should be mapped to model
	secondContent := ojson.Get(outputStr, "request.contents.1")
	if secondContent.Get("role").String() != "model" {
		t.Errorf("Expected role 'model' (mapped from 'assistant'), got '%s'", secondContent.Get("role").String())
	}
}

func TestConvertClaudeRequestToAntigravity_ThinkingBlocks(t *testing.T) {
	cache.ClearSignatureCache("")

	nativeSignature, antigravitySignature := testAntigravityClaudeSignature(t)
	thinkingText := "Let me think..."

	// Pre-cache the signature (simulating a previous response for the same thinking text)
	inputJSON := []byte(`{
		"model": "claude-sonnet-4-5-thinking",
		"messages": [
			{
				"role": "user",
				"content": [{"type": "text", "text": "Test user message"}]
			},
			{
				"role": "assistant",
				"content": [
						{"type": "thinking", "thinking": "` + thinkingText + `", "signature": "` + nativeSignature + `"},
					{"type": "text", "text": "Answer"}
				]
			}
		]
	}`)

	cache.CacheSignature("claude-sonnet-4-5-thinking", thinkingText, nativeSignature)

	output, _ := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5-thinking", inputJSON, false)
	outputStr := string(output)

	// Check thinking block conversion (now in contents.1 due to user message)
	firstPart := ojson.Get(outputStr, "request.contents.1.parts.0")
	if !firstPart.Get("thought").Bool() {
		t.Error("thinking block should have thought: true")
	}
	if firstPart.Get("text").String() != thinkingText {
		t.Error("thinking text mismatch")
	}
	if firstPart.Get("thoughtSignature").String() != antigravitySignature {
		t.Errorf("Expected thoughtSignature '%s', got '%s'", antigravitySignature, firstPart.Get("thoughtSignature").String())
	}
}

func TestValidateBypassMode_AcceptsClaudeSingleAndDoubleLayer(t *testing.T) {
	rawSignature := testAnthropicNativeSignature(t)
	doubleEncoded := base64.StdEncoding.EncodeToString([]byte(rawSignature))

	inputJSON := []byte(`{
		"messages": [
			{
				"role": "assistant",
				"content": [
					{"type": "thinking", "thinking": "one", "signature": "` + rawSignature + `"},
					{"type": "thinking", "thinking": "two", "signature": "claude#` + doubleEncoded + `"}
				]
			}
		]
	}`)

	if err := ValidateClaudeBypassSignatures(inputJSON); err != nil {
		t.Fatalf("ValidateBypassModeSignatures returned error: %v", err)
	}
}

func TestValidateBypassMode_RejectsGeminiSignature(t *testing.T) {
	inputJSON := []byte(`{
		"messages": [
			{
				"role": "assistant",
				"content": [
					{"type": "thinking", "thinking": "one", "signature": "` + testGeminiRawSignature(t) + `"}
				]
			}
		]
	}`)

	err := ValidateClaudeBypassSignatures(inputJSON)
	if err == nil {
		t.Fatal("expected Gemini signature to be rejected")
	}
}

func TestValidateBypassMode_RejectsMissingSignature(t *testing.T) {
	inputJSON := []byte(`{
		"messages": [
			{
				"role": "assistant",
				"content": [
					{"type": "thinking", "thinking": "one"}
				]
			}
		]
	}`)

	err := ValidateClaudeBypassSignatures(inputJSON)
	if err == nil {
		t.Fatal("expected missing signature to be rejected")
	}
	if !strings.Contains(err.Error(), "missing thinking signature") {
		t.Fatalf("expected missing signature message, got: %v", err)
	}
}

func TestValidateBypassMode_RejectsNonREPrefix(t *testing.T) {
	inputJSON := []byte(`{
		"messages": [
			{
				"role": "assistant",
				"content": [
					{"type": "thinking", "thinking": "one", "signature": "` + testNonAnthropicRawSignature(t) + `"}
				]
			}
		]
	}`)

	err := ValidateClaudeBypassSignatures(inputJSON)
	if err == nil {
		t.Fatal("expected non-R/E signature to be rejected")
	}
}

func TestValidateBypassMode_RejectsEPrefixWrongFirstByte(t *testing.T) {
	t.Parallel()
	payload := append([]byte{0x10}, bytes.Repeat([]byte{0x34}, 48)...)
	sig := base64.StdEncoding.EncodeToString(payload)
	if sig[0] != 'E' {
		t.Fatalf("test setup: expected E prefix, got %c", sig[0])
	}

	inputJSON := []byte(`{
		"messages": [{"role": "assistant", "content": [
			{"type": "thinking", "thinking": "t", "signature": "` + sig + `"}
		]}]
	}`)

	err := ValidateClaudeBypassSignatures(inputJSON)
	if err == nil {
		t.Fatal("expected E-prefix with wrong first byte (0x10) to be rejected")
	}
	if !strings.Contains(err.Error(), "0x10") {
		t.Fatalf("expected error to mention 0x10, got: %v", err)
	}
}

func TestValidateBypassMode_RejectsTopLevel12WithoutClaudeTree(t *testing.T) {
	previous := cache.SignatureBypassStrictMode()
	cache.SetSignatureBypassStrictMode(true)
	t.Cleanup(func() {
		cache.SetSignatureBypassStrictMode(previous)
	})

	payload := append([]byte{0x12}, bytes.Repeat([]byte{0x34}, 48)...)
	sig := base64.StdEncoding.EncodeToString(payload)

	inputJSON := []byte(`{
		"messages": [{"role": "assistant", "content": [
			{"type": "thinking", "thinking": "t", "signature": "` + sig + `"}
		]}]
	}`)

	err := ValidateClaudeBypassSignatures(inputJSON)
	if err == nil {
		t.Fatal("expected non-Claude protobuf tree to be rejected in strict mode")
	}
	if !strings.Contains(err.Error(), "malformed protobuf") && !strings.Contains(err.Error(), "Field 2") {
		t.Fatalf("expected protobuf tree error, got: %v", err)
	}
}

func TestValidateBypassMode_NonStrictAccepts12WithoutClaudeTree(t *testing.T) {
	previous := cache.SignatureBypassStrictMode()
	cache.SetSignatureBypassStrictMode(false)
	t.Cleanup(func() {
		cache.SetSignatureBypassStrictMode(previous)
	})

	payload := append([]byte{0x12}, bytes.Repeat([]byte{0x34}, 48)...)
	sig := base64.StdEncoding.EncodeToString(payload)

	inputJSON := []byte(`{
		"messages": [{"role": "assistant", "content": [
			{"type": "thinking", "thinking": "t", "signature": "` + sig + `"}
		]}]
	}`)

	err := ValidateClaudeBypassSignatures(inputJSON)
	if err != nil {
		t.Fatalf("non-strict mode should accept 0x12 without protobuf tree, got: %v", err)
	}
}

func TestValidateBypassMode_RejectsRPrefixInnerNotE(t *testing.T) {
	t.Parallel()
	inner := "F" + strings.Repeat("a", 60)
	outer := base64.StdEncoding.EncodeToString([]byte(inner))
	if outer[0] != 'R' {
		t.Fatalf("test setup: expected R prefix, got %c", outer[0])
	}

	inputJSON := []byte(`{
		"messages": [{"role": "assistant", "content": [
			{"type": "thinking", "thinking": "t", "signature": "` + outer + `"}
		]}]
	}`)

	err := ValidateClaudeBypassSignatures(inputJSON)
	if err == nil {
		t.Fatal("expected R-prefix with non-E inner to be rejected")
	}
}

func TestValidateBypassMode_RejectsInvalidBase64(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		sig  string
	}{
		{"E invalid", "E!!!invalid!!!"},
		{"R invalid", "R$$$invalid$$$"},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			inputJSON := []byte(`{
				"messages": [{"role": "assistant", "content": [
					{"type": "thinking", "thinking": "t", "signature": "` + tt.sig + `"}
				]}]
			}`)
			err := ValidateClaudeBypassSignatures(inputJSON)
			if err == nil {
				t.Fatal("expected invalid base64 to be rejected")
			}
			if !strings.Contains(err.Error(), "base64") {
				t.Fatalf("expected base64 error, got: %v", err)
			}
		})
	}
}

func TestValidateBypassMode_RejectsPrefixStrippedToEmpty(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		sig  string
	}{
		{"prefix only", "claude#"},
		{"prefix with spaces", "claude#   "},
		{"hash only", "#"},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			inputJSON := []byte(`{
				"messages": [{"role": "assistant", "content": [
					{"type": "thinking", "thinking": "t", "signature": "` + tt.sig + `"}
				]}]
			}`)
			err := ValidateClaudeBypassSignatures(inputJSON)
			if err == nil {
				t.Fatal("expected prefix-only signature to be rejected")
			}
		})
	}
}

func TestValidateBypassMode_HandlesMultipleHashMarks(t *testing.T) {
	t.Parallel()
	rawSignature := testAnthropicNativeSignature(t)
	sig := "claude#" + rawSignature + "#extra"

	inputJSON := []byte(`{
		"messages": [{"role": "assistant", "content": [
			{"type": "thinking", "thinking": "t", "signature": "` + sig + `"}
		]}]
	}`)

	err := ValidateClaudeBypassSignatures(inputJSON)
	if err == nil {
		t.Fatal("expected signature with trailing # to be rejected (invalid base64)")
	}
}

func TestValidateBypassMode_HandlesWhitespace(t *testing.T) {
	t.Parallel()
	rawSignature := testAnthropicNativeSignature(t)
	tests := []struct {
		name string
		sig  string
	}{
		{"leading space", " " + rawSignature},
		{"trailing space", rawSignature + " "},
		{"both spaces", " " + rawSignature + " "},
		{"leading tab", "\t" + rawSignature},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			inputJSON := []byte(`{
				"messages": [{"role": "assistant", "content": [
					{"type": "thinking", "thinking": "t", "signature": "` + tt.sig + `"}
				]}]
			}`)
			if err := ValidateClaudeBypassSignatures(inputJSON); err != nil {
				t.Fatalf("expected whitespace-padded signature to be accepted, got: %v", err)
			}
		})
	}
}

func TestValidateBypassMode_RejectsOversizedSignature(t *testing.T) {
	t.Parallel()
	sig := strings.Repeat("A", maxBypassSignatureLen+1)

	inputJSON := []byte(`{
		"messages": [{"role": "assistant", "content": [
			{"type": "thinking", "thinking": "t", "signature": "` + sig + `"}
		]}]
	}`)

	err := ValidateClaudeBypassSignatures(inputJSON)
	if err == nil {
		t.Fatal("expected oversized signature to be rejected")
	}
	if !strings.Contains(err.Error(), "maximum length") {
		t.Fatalf("expected length error, got: %v", err)
	}
}

func TestValidateBypassMode_StrictAcceptsSignatureBetween16KiBAnd32MiB(t *testing.T) {
	previous := cache.SignatureBypassStrictMode()
	cache.SetSignatureBypassStrictMode(true)
	t.Cleanup(func() {
		cache.SetSignatureBypassStrictMode(previous)
	})

	payload := buildClaudeSignaturePayload(t, 12, uint64Ptr(2), strings.Repeat("m", 20000), true)
	sig := base64.StdEncoding.EncodeToString(payload)
	if len(sig) <= 1<<14 {
		t.Fatalf("test setup: signature should exceed previous 16KiB guardrail, got %d", len(sig))
	}
	if len(sig) > maxBypassSignatureLen {
		t.Fatalf("test setup: signature should remain within new max length, got %d", len(sig))
	}

	inputJSON := []byte(`{
		"messages": [{"role": "assistant", "content": [
			{"type": "thinking", "thinking": "t", "signature": "` + sig + `"}
		]}]
	}`)

	if err := ValidateClaudeBypassSignatures(inputJSON); err != nil {
		t.Fatalf("expected strict mode to accept signature below 32MiB max, got: %v", err)
	}
}

func TestResolveBypassModeSignature_TrimsWhitespace(t *testing.T) {
	previous := cache.SignatureCacheEnabled()
	cache.SetSignatureCacheEnabled(false)
	t.Cleanup(func() {
		cache.SetSignatureCacheEnabled(previous)
	})

	rawSignature := testAnthropicNativeSignature(t)
	expected := resolveBypassModeSignature(rawSignature)
	if expected == "" {
		t.Fatal("test setup: expected non-empty normalized signature")
	}

	got := resolveBypassModeSignature(rawSignature + "  ")
	if got != expected {
		t.Fatalf("expected trailing whitespace to be trimmed:\n  got:  %q\n  want: %q", got, expected)
	}
}

func TestConvertClaudeRequestToAntigravity_BypassModeNormalizesESignature(t *testing.T) {
	cache.ClearSignatureCache("")
	previous := cache.SignatureCacheEnabled()
	cache.SetSignatureCacheEnabled(false)
	t.Cleanup(func() {
		cache.SetSignatureCacheEnabled(previous)
		cache.ClearSignatureCache("")
	})

	thinkingText := "Let me think..."
	cachedSignature := base64.StdEncoding.EncodeToString([]byte(testMinimalAnthropicSignature(t)))
	rawSignature := testAnthropicNativeSignature(t)
	expectedSignature := base64.StdEncoding.EncodeToString([]byte(rawSignature))

	cache.CacheSignature("claude-sonnet-4-5-thinking", thinkingText, cachedSignature)

	inputJSON := []byte(`{
		"model": "claude-sonnet-4-5-thinking",
		"messages": [
			{
				"role": "assistant",
				"content": [
					{"type": "thinking", "thinking": "` + thinkingText + `", "signature": "` + rawSignature + `"},
					{"type": "text", "text": "Answer"}
				]
			}
		]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5-thinking", inputJSON, false)
	outputStr := string(output)

	part := ojson.Get(outputStr, "request.contents.0.parts.0")
	if part.Get("thoughtSignature").String() != expectedSignature {
		t.Fatalf("Expected bypass-mode signature '%s', got '%s'", expectedSignature, part.Get("thoughtSignature").String())
	}
	if part.Get("thoughtSignature").String() == cachedSignature {
		t.Fatal("Bypass mode should not reuse cached signature")
	}
}

func TestConvertClaudeRequestToAntigravity_BypassModePreservesShortValidSignature(t *testing.T) {
	cache.ClearSignatureCache("")
	previous := cache.SignatureCacheEnabled()
	cache.SetSignatureCacheEnabled(false)
	t.Cleanup(func() {
		cache.SetSignatureCacheEnabled(previous)
		cache.ClearSignatureCache("")
	})

	rawSignature := testMinimalAnthropicSignature(t)
	expectedSignature := base64.StdEncoding.EncodeToString([]byte(rawSignature))
	inputJSON := []byte(`{
		"model": "claude-sonnet-4-5-thinking",
		"messages": [
			{
				"role": "assistant",
				"content": [
					{"type": "thinking", "thinking": "tiny", "signature": "` + rawSignature + `"},
					{"type": "text", "text": "Answer"}
				]
			}
		]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5-thinking", inputJSON, false)
	parts := ojson.GetBytesNoCopy(output, "request.contents.0.parts").Array()
	if len(parts) != 2 {
		t.Fatalf("expected thinking part to be preserved in bypass mode, got %d parts", len(parts))
	}
	if parts[0].Get("thoughtSignature").String() != expectedSignature {
		t.Fatalf("expected normalized short signature %q, got %q", expectedSignature, parts[0].Get("thoughtSignature").String())
	}
	if !parts[0].Get("thought").Bool() {
		t.Fatalf("expected first part to remain a thought block, got %s", parts[0].Raw)
	}
	if parts[1].Get("text").String() != "Answer" {
		t.Fatalf("expected trailing text part, got %s", parts[1].Raw)
	}
	if thoughtSig := ojson.GetBytesNoCopy(output, "request.contents.0.parts.1.thoughtSignature").String(); thoughtSig != "" {
		t.Fatalf("expected plain text part to have no thought signature, got %q", thoughtSig)
	}
	if functionSig := ojson.GetBytesNoCopy(output, "request.contents.0.parts.0.functionCall.thoughtSignature").String(); functionSig != "" {
		t.Fatalf("unexpected functionCall payload in thinking part: %q", functionSig)
	}
}

func TestInspectClaudeSignaturePayload_ExtractsSpecTree(t *testing.T) {
	t.Parallel()
	payload := buildClaudeSignaturePayload(t, 12, uint64Ptr(2), "claude-sonnet-4-6", true)

	tree, err := inspectClaudeSignaturePayload(payload, 1)
	if err != nil {
		t.Fatalf("expected structured Claude payload to parse, got: %v", err)
	}
	if tree.RoutingClass != "routing_class_12" {
		t.Fatalf("routing_class = %q, want routing_class_12", tree.RoutingClass)
	}
	if tree.InfrastructureClass != "infra_google" {
		t.Fatalf("infrastructure_class = %q, want infra_google", tree.InfrastructureClass)
	}
	if tree.SchemaFeatures != "extended_model_tagged_schema" {
		t.Fatalf("schema_features = %q, want extended_model_tagged_schema", tree.SchemaFeatures)
	}
	if tree.ModelText != "claude-sonnet-4-6" {
		t.Fatalf("model_text = %q, want claude-sonnet-4-6", tree.ModelText)
	}
}

func TestInspectDoubleLayerSignature_TracksEncodingLayers(t *testing.T) {
	t.Parallel()
	inner := base64.StdEncoding.EncodeToString(buildClaudeSignaturePayload(t, 11, uint64Ptr(2), "", false))
	outer := base64.StdEncoding.EncodeToString([]byte(inner))

	tree, err := inspectDoubleLayerSignature(outer)
	if err != nil {
		t.Fatalf("expected double-layer Claude signature to parse, got: %v", err)
	}
	if tree.EncodingLayers != 2 {
		t.Fatalf("encoding_layers = %d, want 2", tree.EncodingLayers)
	}
	if tree.LegacyRouteHint != "legacy_vertex_direct" {
		t.Fatalf("legacy_route_hint = %q, want legacy_vertex_direct", tree.LegacyRouteHint)
	}
}

func TestConvertClaudeRequestToAntigravity_CacheModeAcceptsNativeSignature(t *testing.T) {
	cache.ClearSignatureCache("")
	previous := cache.SignatureCacheEnabled()
	cache.SetSignatureCacheEnabled(true)
	t.Cleanup(func() {
		cache.SetSignatureCacheEnabled(previous)
		cache.ClearSignatureCache("")
	})

	rawSignature := testAnthropicNativeSignature(t)
	expectedAntigravitySig := base64.StdEncoding.EncodeToString([]byte(rawSignature))
	inputJSON := []byte(`{
		"model": "claude-sonnet-4-5-thinking",
		"messages": [
			{
				"role": "assistant",
				"content": [
					{"type": "thinking", "thinking": "Let me think...", "signature": "` + rawSignature + `"},
					{"type": "text", "text": "Answer"}
				]
			}
		]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5-thinking", inputJSON, false)
	parts := ojson.GetBytesNoCopy(output, "request.contents.0.parts").Array()
	if len(parts) != 2 {
		t.Fatalf("Expected native signature thinking block to be preserved in cache mode, got %d parts; output=%s", len(parts), output)
	}
	if !parts[0].Get("thought").Bool() || parts[0].Get("thoughtSignature").String() != expectedAntigravitySig {
		t.Fatalf("Expected normalized thinking part with signature %s, got %s", expectedAntigravitySig, parts[0].Raw)
	}
	if parts[1].Get("text").String() != "Answer" {
		t.Fatalf("Expected remaining text part, got %s", parts[1].Raw)
	}
}

func TestConvertClaudeRequestToAntigravity_CacheModeDropsInvalidSignature(t *testing.T) {
	cache.ClearSignatureCache("")
	previous := cache.SignatureCacheEnabled()
	cache.SetSignatureCacheEnabled(true)
	t.Cleanup(func() {
		cache.SetSignatureCacheEnabled(previous)
		cache.ClearSignatureCache("")
	})

	// Seed cache with a valid signature for the same thinking text.
	validNativeSig := testAnthropicNativeSignature(t)
	cache.CacheSignature("claude-sonnet-4-5-thinking", "Let me think...", validNativeSig)

	// Client explicitly sends an invalid signature. Cache MUST NOT be used to replace it.
	invalidRawSignature := testNonAnthropicRawSignature(t)
	inputJSON := []byte(`{
		"model": "claude-sonnet-4-5-thinking",
		"messages": [
			{
				"role": "assistant",
				"content": [
					{"type": "thinking", "thinking": "Let me think...", "signature": "` + invalidRawSignature + `"},
					{"type": "text", "text": "Answer"}
				]
			}
		]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5-thinking", inputJSON, false)
	parts := ojson.GetBytesNoCopy(output, "request.contents.0.parts").Array()
	if len(parts) != 1 {
		t.Fatalf("Expected invalid signature thinking block to be dropped in cache mode even if cache exists, got %d parts", len(parts))
	}
	if parts[0].Get("text").String() != "Answer" {
		t.Fatalf("Expected remaining text part, got %s", parts[0].Raw)
	}
}

func TestConvertClaudeRequestToAntigravity_CacheModeRecoversSignatureWhenClientOmitsSignature(t *testing.T) {
	cache.ClearSignatureCache("")
	previous := cache.SignatureCacheEnabled()
	cache.SetSignatureCacheEnabled(true)
	t.Cleanup(func() {
		cache.SetSignatureCacheEnabled(previous)
		cache.ClearSignatureCache("")
	})

	validNativeSig := testAnthropicNativeSignature(t)
	expectedAntigravitySig := base64.StdEncoding.EncodeToString([]byte(validNativeSig))
	ctx := cache.WithSignatureCacheScope(context.Background(), "test-account")
	cache.CacheSignatureBestEffort(ctx, "claude-sonnet-4-5-thinking", "Let me think...", validNativeSig)

	// Client omitted signature (signature is empty or absent).
	inputJSON := []byte(`{
		"model": "claude-sonnet-4-5-thinking",
		"messages": [
			{
				"role": "assistant",
				"content": [
					{"type": "thinking", "thinking": "Let me think...", "signature": ""},
					{"type": "text", "text": "Answer"}
				]
			}
		]
	}`)

	translated := sdktranslator.TranslateRequestEnvelope(ctx, sdktranslator.FormatClaude, sdktranslator.FormatAntigravity, sdktranslator.RequestEnvelope{
		Format: sdktranslator.FormatClaude,
		Model:  "claude-sonnet-4-5-thinking",
		Body:   inputJSON,
	})
	if translated.Err != nil {
		t.Fatalf("TranslateRequestEnvelope() error = %v", translated.Err)
	}
	parts := ojson.GetBytesNoCopy(translated.Body, "request.contents.0.parts").Array()
	if len(parts) != 2 {
		t.Fatalf("Expected omitted signature thinking block to be recovered from cache, got %d parts; output=%s", len(parts), translated.Body)
	}
	if !parts[0].Get("thought").Bool() || parts[0].Get("thoughtSignature").String() != expectedAntigravitySig {
		t.Fatalf("Expected recovered thinking part with signature %s, got %s", expectedAntigravitySig, parts[0].Raw)
	}
	if parts[1].Get("text").String() != "Answer" {
		t.Fatalf("Expected remaining text part, got %s", parts[1].Raw)
	}
}

func TestConvertClaudeRequestToAntigravity_BypassModeDropsInvalidSignature(t *testing.T) {
	cache.ClearSignatureCache("")
	previous := cache.SignatureCacheEnabled()
	cache.SetSignatureCacheEnabled(false)
	t.Cleanup(func() {
		cache.SetSignatureCacheEnabled(previous)
		cache.ClearSignatureCache("")
	})

	invalidRawSignature := testNonAnthropicRawSignature(t)
	inputJSON := []byte(`{
		"model": "claude-sonnet-4-5-thinking",
		"messages": [
			{
				"role": "assistant",
				"content": [
					{"type": "thinking", "thinking": "Let me think...", "signature": "` + invalidRawSignature + `"},
					{"type": "text", "text": "Answer"}
				]
			}
		]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5-thinking", inputJSON, false)
	outputStr := string(output)

	parts := ojson.Get(outputStr, "request.contents.0.parts").Array()
	if len(parts) != 1 {
		t.Fatalf("Expected invalid thinking block to be removed, got %d parts", len(parts))
	}
	if parts[0].Get("text").String() != "Answer" {
		t.Fatalf("Expected remaining text part, got %s", parts[0].Raw)
	}
	if parts[0].Get("thought").Bool() {
		t.Fatal("Invalid raw signature should not preserve thinking block")
	}
}

func TestConvertClaudeRequestToAntigravity_LogsDroppedInvalidThinkingSignature(t *testing.T) {
	cache.ClearSignatureCache("")
	previous := cache.SignatureCacheEnabled()
	cache.SetSignatureCacheEnabled(false)
	t.Cleanup(func() {
		cache.SetSignatureCacheEnabled(previous)
		cache.ClearSignatureCache("")
	})

	hook := newSignatureDebugHook(t)
	invalidRawSignature := testNonAnthropicRawSignature(t)
	inputJSON := []byte(`{
		"model": "claude-sonnet-4-5-thinking",
		"messages": [
			{
				"role": "assistant",
				"content": [
					{"type": "thinking", "thinking": "Let me think...", "signature": "` + invalidRawSignature + `"},
					{"type": "text", "text": "Answer"}
				]
			}
		]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5-thinking", inputJSON, false)
	parts := ojson.GetBytesNoCopy(output, "request.contents.0.parts").Array()
	if len(parts) != 1 || parts[0].Get("text").String() != "Answer" {
		t.Fatalf("expected invalid thinking block to be dropped, output: %s", output)
	}

	found := false
	for _, entry := range hook.AllEntries() {
		if entry.Level != log.DebugLevel {
			continue
		}
		if entry.Data["component"] != "signature_sanitizer" ||
			entry.Data["translator"] != "antigravity_claude" ||
			entry.Data["action"] != "drop_thinking_block" {
			continue
		}
		if entry.Data["model"] != "claude-sonnet-4-5-thinking" {
			t.Fatalf("model field = %v, want claude-sonnet-4-5-thinking", entry.Data["model"])
		}
		found = true
	}
	if !found {
		t.Fatal("expected debug log for dropped Antigravity Claude thinking signature")
	}
	assertSignatureDebugDoesNotLeak(t, hook, invalidRawSignature)
}

func TestConvertClaudeRequestToAntigravity_BypassModeDropsGeminiSignature(t *testing.T) {
	cache.ClearSignatureCache("")
	previous := cache.SignatureCacheEnabled()
	cache.SetSignatureCacheEnabled(false)
	t.Cleanup(func() {
		cache.SetSignatureCacheEnabled(previous)
		cache.ClearSignatureCache("")
	})

	geminiPayload := append([]byte{0x0A}, bytes.Repeat([]byte{0x56}, 48)...)
	geminiSig := base64.StdEncoding.EncodeToString(geminiPayload)
	inputJSON := []byte(`{
		"model": "claude-sonnet-4-5-thinking",
		"messages": [
			{
				"role": "assistant",
				"content": [
					{"type": "thinking", "thinking": "hmm", "signature": "` + geminiSig + `"},
					{"type": "text", "text": "Answer"}
				]
			}
		]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5-thinking", inputJSON, false)
	parts := ojson.GetBytesNoCopy(output, "request.contents.0.parts").Array()
	if len(parts) != 1 {
		t.Fatalf("expected Gemini-signed thinking block to be dropped, got %d parts", len(parts))
	}
	if parts[0].Get("text").String() != "Answer" {
		t.Fatalf("expected remaining text part, got %s", parts[0].Raw)
	}
}

func TestConvertClaudeRequestToAntigravity_BypassModeDropsGeminiEPrefixSignature(t *testing.T) {
	cache.ClearSignatureCache("")
	previous := cache.SignatureCacheEnabled()
	cache.SetSignatureCacheEnabled(false)
	t.Cleanup(func() {
		cache.SetSignatureCacheEnabled(previous)
		cache.ClearSignatureCache("")
	})

	geminiSig := testGeminiEPrefixSignature(t)
	inputJSON := []byte(`{
		"model": "claude-sonnet-4-5-thinking",
		"messages": [
			{
				"role": "assistant",
				"content": [
					{"type": "thinking", "thinking": "hmm", "signature": "` + geminiSig + `"},
					{"type": "text", "text": "Answer"}
				]
			}
		]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5-thinking", inputJSON, false)
	parts := ojson.GetBytesNoCopy(output, "request.contents.0.parts").Array()
	if len(parts) != 1 {
		t.Fatalf("expected Gemini E-prefix signed thinking block to be dropped, got %d parts: %s", len(parts), output)
	}
	if parts[0].Get("text").String() != "Answer" {
		t.Fatalf("expected remaining text part, got %s", parts[0].Raw)
	}
	if strings.Contains(string(output), geminiSig) {
		t.Fatalf("Gemini E-prefix signature should not be forwarded. Output: %s", output)
	}
}

func TestConvertClaudeRequestToAntigravity_ThinkingBlockWithoutSignature(t *testing.T) {
	cache.ClearSignatureCache("")

	// Unsigned thinking blocks should be removed entirely (not converted to text)
	inputJSON := []byte(`{
		"model": "claude-sonnet-4-5-thinking",
		"messages": [
			{
				"role": "assistant",
				"content": [
					{"type": "thinking", "thinking": "Let me think..."},
					{"type": "text", "text": "Answer"}
				]
			}
		]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5-thinking", inputJSON, false)
	outputStr := string(output)

	// Without signature, thinking block should be removed (not converted to text)
	parts := ojson.Get(outputStr, "request.contents.0.parts").Array()
	if len(parts) != 1 {
		t.Fatalf("Expected 1 part (thinking removed), got %d", len(parts))
	}

	// Only text part should remain
	if parts[0].Get("thought").Bool() {
		t.Error("Thinking block should be removed, not preserved")
	}
	if parts[0].Get("text").String() != "Answer" {
		t.Errorf("Expected text 'Answer', got '%s'", parts[0].Get("text").String())
	}
}

func TestConvertClaudeRequestToAntigravity_ToolDeclarations(t *testing.T) {
	inputJSON := []byte(`{
		"model": "claude-3-5-sonnet-20240620",
		"messages": [],
		"tools": [
			{
				"name": "test_tool",
				"description": "A test tool",
				"input_schema": {
					"type": "object",
					"properties": {
						"name": {"type": "string"}
					},
					"required": ["name"]
				}
			}
		]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("gemini-1.5-pro", inputJSON, false)
	outputStr := string(output)

	// Check tools structure
	tools := ojson.Get(outputStr, "request.tools")
	if !tools.Exists() {
		t.Error("Tools should exist in output")
	}

	funcDecl := ojson.Get(outputStr, "request.tools.0.functionDeclarations.0")
	if funcDecl.Get("name").String() != "test_tool" {
		t.Errorf("Expected tool name 'test_tool', got '%s'", funcDecl.Get("name").String())
	}

	// Check input_schema renamed to parametersJsonSchema
	if funcDecl.Get("parametersJsonSchema").Exists() {
		t.Log("parametersJsonSchema exists (expected)")
	}
	if funcDecl.Get("input_schema").Exists() {
		t.Error("input_schema should be removed")
	}
}

func TestConvertClaudeRequestToAntigravity_DeduplicatesAndDisambiguatesTools(t *testing.T) {
	first := "mcp__plugin_cloudflare_cloudflare-builds__workers_builds_get_build"
	second := "mcp__plugin_cloudflare_cloudflare-builds__workers_builds_get_build_logs"
	inputJSON := []byte(`{
		"messages":[
			{"role":"assistant","content":[{"type":"tool_use","id":"call_1","name":"` + second + `","input":{}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1","content":"ok"}]}
		],
		"tools":[
			{"name":"lookup","input_schema":{"type":"object"}},
			{"name":"lookup","description":"duplicate","input_schema":{"type":"object"}},
			{"name":"` + first + `","input_schema":{"type":"object"}},
			{"name":"` + second + `","input_schema":{"type":"object"}}
		],
		"tool_choice":{"type":"tool","name":"` + second + `"}
	}`)

	out, _ := ConvertClaudeRequestToAntigravity("gemini-3-flash", inputJSON, false)
	declarations := ojson.GetBytesNoCopy(out, "request.tools.0.functionDeclarations").Array()
	if len(declarations) != 3 {
		t.Fatalf("declaration count = %d, want 3. Output: %s", len(declarations), out)
	}
	firstMapped := declarations[1].Get("name").String()
	secondMapped := declarations[2].Get("name").String()
	if firstMapped == secondMapped || len(secondMapped) > 64 {
		t.Fatalf("collision names = %q and %q, want distinct names <= 64 chars", firstMapped, secondMapped)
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

func TestConvertClaudeRequestToAntigravity_MapsToolResultNameOnce(t *testing.T) {
	inputJSON := []byte(`{
		"messages":[
			{"role":"assistant","content":[{"type":"tool_use","id":"call_1","name":"read/file","input":{}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1","content":"ok"}]}
		],
		"tools":[
			{"name":"read/file","input_schema":{"type":"object"}},
			{"name":"read_file","input_schema":{"type":"object"}}
		]
	}`)

	out, _ := ConvertClaudeRequestToAntigravity("gemini-3-flash", inputJSON, false)
	callName := ojson.GetBytesNoCopy(out, "request.contents.0.parts.0.functionCall.name").String()
	responseName := ojson.GetBytesNoCopy(out, "request.contents.1.parts.0.functionResponse.name").String()
	if callName == "" || responseName != callName {
		t.Fatalf("function names call=%q response=%q, want the same non-empty mapping. Output: %s", callName, responseName, out)
	}
}

func TestConvertClaudeRequestToAntigravity_ToolChoice_SpecificTool(t *testing.T) {
	inputJSON := []byte(`{
		"model": "gemini-3-flash-preview",
		"messages": [
			{
				"role": "user",
				"content": [
					{"type": "text", "text": "hi"}
				]
			}
		],
		"tools": [
			{
				"name": "json",
				"description": "A JSON tool",
				"input_schema": {
					"type": "object",
					"properties": {}
				}
			}
		],
		"tool_choice": {"type": "tool", "name": "json"}
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("gemini-3-flash-preview", inputJSON, false)
	outputStr := string(output)

	if got := ojson.Get(outputStr, "request.toolConfig.functionCallingConfig.mode").String(); got != "ANY" {
		t.Fatalf("Expected toolConfig.functionCallingConfig.mode 'ANY', got '%s'", got)
	}
	allowed := ojson.Get(outputStr, "request.toolConfig.functionCallingConfig.allowedFunctionNames").Array()
	if len(allowed) != 1 || allowed[0].String() != "json" {
		t.Fatalf("Expected allowedFunctionNames ['json'], got %s", ojson.Get(outputStr, "request.toolConfig.functionCallingConfig.allowedFunctionNames").Raw)
	}
}

func TestConvertClaudeRequestToAntigravity_ToolUse(t *testing.T) {
	inputJSON := []byte(`{
		"model": "claude-3-5-sonnet-20240620",
		"messages": [
			{
				"role": "assistant",
				"content": [
					{
						"type": "tool_use",
						"id": "call_123",
						"name": "get_weather",
						"input": "{\"location\": \"Paris\"}"
					}
				]
			}
		]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5", inputJSON, false)
	outputStr := string(output)

	// Now we expect only 1 part (tool_use), no dummy thinking block injected
	parts := ojson.Get(outputStr, "request.contents.0.parts").Array()
	if len(parts) != 1 {
		t.Fatalf("Expected 1 part (tool only, no dummy injection), got %d", len(parts))
	}

	// Check function call conversion at parts[0]
	funcCall := parts[0].Get("functionCall")
	if !funcCall.Exists() {
		t.Error("functionCall should exist at parts[0]")
	}
	if funcCall.Get("name").String() != "get_weather" {
		t.Errorf("Expected function name 'get_weather', got '%s'", funcCall.Get("name").String())
	}
	if funcCall.Get("id").String() != "call_123" {
		t.Errorf("Expected function id 'call_123', got '%s'", funcCall.Get("id").String())
	}
	if parts[0].Get("thoughtSignature").Exists() {
		t.Errorf("Expected no thoughtSignature without valid Claude thinking signature, got '%s'", parts[0].Get("thoughtSignature").String())
	}
}

func TestConvertClaudeRequestToAntigravity_ToolUsePreservesPresentNonObjectInput(t *testing.T) {
	tests := []struct {
		name             string
		inputJSON        string
		wantArgs         string
		wantFunctionCall bool
	}{
		{name: "plain string", inputJSON: `"plain"`, wantArgs: `"plain"`, wantFunctionCall: true},
		{name: "array", inputJSON: `[1,"two"]`, wantArgs: `[1,"two"]`, wantFunctionCall: true},
		{name: "number", inputJSON: `42`, wantArgs: `42`, wantFunctionCall: true},
		{name: "boolean", inputJSON: `true`, wantArgs: `true`, wantFunctionCall: true},
		{name: "null", inputJSON: `null`, wantArgs: `{}`, wantFunctionCall: true},
		{name: "missing", wantArgs: `{}`, wantFunctionCall: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			inputField := ""
			if tc.inputJSON != "" {
				inputField = fmt.Sprintf(`,"input":%s`, tc.inputJSON)
			}
			inputJSON := []byte(fmt.Sprintf(`{
				"model": "claude-sonnet-4-5",
				"messages": [{
					"role": "assistant",
					"content": [{
						"type": "tool_use",
						"id": "call_123",
						"name": "run"%s
					}]
				}]
			}`, inputField))

			output, _ := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5", inputJSON, false)
			part := ojson.GetBytesNoCopy(output, "request.contents.0.parts.0")
			functionCall := part.Get("functionCall")
			if tc.wantFunctionCall {
				if !functionCall.Exists() {
					t.Fatalf("functionCall should exist, output: %s", output)
				}
				if got := functionCall.Get("args").Raw; got != tc.wantArgs {
					t.Fatalf("functionCall.args = %q, want %q; output: %s", got, tc.wantArgs, output)
				}
				return
			}
			if functionCall.Exists() {
				t.Fatalf("missing input should not create functionCall, output: %s", output)
			}
		})
	}
}

func TestConvertClaudeRequestToAntigravity_ToolUseWithoutInputPreservesToolResultPair(t *testing.T) {
	inputJSON := []byte(`{
		"model": "claude-sonnet-4-5",
		"messages": [
			{
				"role": "user",
				"content": "What time is it?"
			},
			{
				"role": "assistant",
				"content": [{
					"type": "tool_use",
					"id": "toolu_1",
					"name": "get_time"
				}]
			},
			{
				"role": "user",
				"content": [{
					"type": "tool_result",
					"tool_use_id": "toolu_1",
					"content": "12:00"
				}]
			}
		]
	}`)

	output, err := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5", inputJSON, false)
	if err != nil {
		t.Fatalf("ConvertClaudeRequestToAntigravity() error = %v", err)
	}

	contents := ojson.GetBytesNoCopy(output, "request.contents").Array()
	if len(contents) != 3 {
		t.Fatalf("request.contents length = %d, want 3; output: %s", len(contents), output)
	}
	functionCall := contents[1].Get("parts.0.functionCall")
	if !functionCall.Exists() {
		t.Fatalf("assistant functionCall is missing; output: %s", output)
	}
	if got := functionCall.Get("id").String(); got != "toolu_1" {
		t.Fatalf("functionCall.id = %q, want toolu_1", got)
	}
	if got := functionCall.Get("name").String(); got != "get_time" {
		t.Fatalf("functionCall.name = %q, want get_time", got)
	}
	if got := functionCall.Get("args").Raw; got != `{}` {
		t.Fatalf("functionCall.args = %q, want {}; output: %s", got, output)
	}
	functionResponse := contents[2].Get("parts.0.functionResponse")
	if !functionResponse.Exists() {
		t.Fatalf("user functionResponse is missing; output: %s", output)
	}
	if got := functionResponse.Get("id").String(); got != "toolu_1" {
		t.Fatalf("functionResponse.id = %q, want toolu_1", got)
	}
	if got := functionResponse.Get("name").String(); got != "get_time" {
		t.Fatalf("functionResponse.name = %q, want get_time", got)
	}
}

func TestConvertClaudeRequestToAntigravity_ToolUse_DropsInvalidThoughtSignatureOnly(t *testing.T) {
	hook := newSignatureDebugHook(t)
	rawSignature := "skip_thought_signature_validator"
	inputJSON := []byte(`{
		"model": "claude-sonnet-4-5",
		"messages": [
			{
				"role": "assistant",
				"content": [
					{
						"type": "tool_use",
						"id": "call_123",
						"name": "get_weather",
						"input": "{\"location\": \"Paris\"}",
						"signature": "` + rawSignature + `"
					}
				]
			}
		]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5", inputJSON, false)
	part := ojson.GetBytesNoCopy(output, "request.contents.0.parts.0")

	if !part.Get("functionCall").Exists() {
		t.Fatalf("functionCall should be preserved, output: %s", output)
	}
	if got := part.Get("functionCall.name").String(); got != "get_weather" {
		t.Fatalf("functionCall.name = %q, want get_weather", got)
	}
	if part.Get("thoughtSignature").Exists() {
		t.Fatalf("invalid thoughtSignature should be removed, output: %s", output)
	}

	found := false
	for _, entry := range hook.AllEntries() {
		if entry.Level != log.DebugLevel {
			continue
		}
		if entry.Data["component"] != "signature_sanitizer" ||
			entry.Data["translator"] != "antigravity_claude" ||
			entry.Data["action"] != "drop_tool_use_signature" {
			continue
		}
		found = true
	}
	if !found {
		t.Fatal("expected debug log for dropped Antigravity Claude tool_use signature")
	}
	assertSignatureDebugDoesNotLeak(t, hook, rawSignature)
}

func TestConvertClaudeRequestToAntigravity_ToolUse_DoesNotReuseThinkingSignature(t *testing.T) {
	cache.ClearSignatureCache("")

	nativeSignature, _ := testAntigravityClaudeSignature(t)
	thinkingText := "Let me think..."

	inputJSON := []byte(`{
		"model": "claude-sonnet-4-5-thinking",
		"messages": [
			{
				"role": "user",
				"content": [{"type": "text", "text": "Test user message"}]
			},
			{
				"role": "assistant",
				"content": [
						{"type": "thinking", "thinking": "` + thinkingText + `", "signature": "` + nativeSignature + `"},
					{
						"type": "tool_use",
						"id": "call_123",
						"name": "get_weather",
						"input": "{\"location\": \"Paris\"}"
					}
				]
			}
		]
	}`)

	cache.CacheSignature("claude-sonnet-4-5-thinking", thinkingText, nativeSignature)

	output, _ := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5-thinking", inputJSON, false)
	outputStr := string(output)

	part := ojson.Get(outputStr, "request.contents.1.parts.1")
	if part.Get("functionCall.name").String() != "get_weather" {
		t.Errorf("Expected functionCall, got %s", part.Raw)
	}
	if part.Get("thoughtSignature").Exists() {
		t.Fatalf("tool_use should not reuse preceding thinking thoughtSignature, output: %s", output)
	}
}

func TestConvertClaudeRequestToAntigravity_ReorderThinking(t *testing.T) {
	cache.ClearSignatureCache("")

	// Case: text block followed by thinking block -> should be reordered to thinking first
	nativeSignature, _ := testAntigravityClaudeSignature(t)
	thinkingText := "Planning..."

	inputJSON := []byte(`{
		"model": "claude-sonnet-4-5-thinking",
		"messages": [
			{
				"role": "user",
				"content": [{"type": "text", "text": "Test user message"}]
			},
			{
				"role": "assistant",
				"content": [
					{"type": "text", "text": "Here is the plan."},
						{"type": "thinking", "thinking": "` + thinkingText + `", "signature": "` + nativeSignature + `"}
				]
			}
		]
	}`)

	cache.CacheSignature("claude-sonnet-4-5-thinking", thinkingText, nativeSignature)

	output, _ := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5-thinking", inputJSON, false)
	outputStr := string(output)

	// Verify order: Thinking block MUST be first (now in contents.1 due to user message)
	parts := ojson.Get(outputStr, "request.contents.1.parts").Array()
	if len(parts) != 2 {
		t.Fatalf("Expected 2 parts, got %d", len(parts))
	}

	if !parts[0].Get("thought").Bool() {
		t.Error("First part should be thinking block after reordering")
	}
	if parts[1].Get("text").String() != "Here is the plan." {
		t.Error("Second part should be text block")
	}
}

func TestConvertClaudeRequestToAntigravity_ReorderTextAfterFunctionCall(t *testing.T) {
	// Bug: text part after tool_use in an assistant message causes Antigravity
	// to split at functionCall boundary, creating an extra assistant turn that
	// breaks tool_use↔tool_result adjacency (upstream issue #989).
	// Fix: reorder parts so functionCall comes last.
	inputJSON := []byte(`{
		"model": "claude-sonnet-4-5",
		"messages": [
			{
				"role": "assistant",
				"content": [
					{"type": "text", "text": "Let me check..."},
					{
						"type": "tool_use",
						"id": "call_abc",
						"name": "Read",
						"input": {"file": "test.go"}
					},
					{"type": "text", "text": "Reading the file now"}
				]
			},
			{
				"role": "user",
				"content": [
					{
						"type": "tool_result",
						"tool_use_id": "call_abc",
						"content": "file content"
					}
				]
			}
		]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5", inputJSON, false)
	outputStr := string(output)

	parts := ojson.Get(outputStr, "request.contents.0.parts").Array()
	if len(parts) != 3 {
		t.Fatalf("Expected 3 parts, got %d", len(parts))
	}

	// Text parts should come before functionCall
	if parts[0].Get("text").String() != "Let me check..." {
		t.Errorf("Expected first text part first, got %s", parts[0].Raw)
	}
	if parts[1].Get("text").String() != "Reading the file now" {
		t.Errorf("Expected second text part second, got %s", parts[1].Raw)
	}
	if !parts[2].Get("functionCall").Exists() {
		t.Errorf("Expected functionCall last, got %s", parts[2].Raw)
	}
	if parts[2].Get("functionCall.name").String() != "Read" {
		t.Errorf("Expected functionCall name 'Read', got '%s'", parts[2].Get("functionCall.name").String())
	}
}

func TestConvertClaudeRequestToAntigravity_ReorderParallelFunctionCalls(t *testing.T) {
	inputJSON := []byte(`{
		"model": "claude-sonnet-4-5",
		"messages": [
			{
				"role": "assistant",
				"content": [
					{"type": "text", "text": "Reading both files."},
					{
						"type": "tool_use",
						"id": "call_1",
						"name": "Read",
						"input": {"file": "a.go"}
					},
					{"type": "text", "text": "And this one too."},
					{
						"type": "tool_use",
						"id": "call_2",
						"name": "Read",
						"input": {"file": "b.go"}
					}
				]
			}
		]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5", inputJSON, false)
	outputStr := string(output)

	parts := ojson.Get(outputStr, "request.contents.0.parts").Array()
	if len(parts) != 4 {
		t.Fatalf("Expected 4 parts, got %d", len(parts))
	}

	if parts[0].Get("text").String() != "Reading both files." {
		t.Errorf("Expected first text, got %s", parts[0].Raw)
	}
	if parts[1].Get("text").String() != "And this one too." {
		t.Errorf("Expected second text, got %s", parts[1].Raw)
	}
	if parts[2].Get("functionCall.name").String() != "Read" || parts[2].Get("functionCall.id").String() != "call_1" {
		t.Errorf("Expected fc1 third, got %s", parts[2].Raw)
	}
	if parts[3].Get("functionCall.name").String() != "Read" || parts[3].Get("functionCall.id").String() != "call_2" {
		t.Errorf("Expected fc2 fourth, got %s", parts[3].Raw)
	}
}

func TestConvertClaudeRequestToAntigravity_AlignsPermutedParallelToolResultsWithMixedText(t *testing.T) {
	inputJSON := []byte(`{
		"model":"gemini-3.7-flash-high",
		"messages":[
			{"role":"assistant","content":[
				{"type":"tool_use","id":"call_1620603","name":"Read","input":{"file_path":"/tmp/1"}},
				{"type":"tool_use","id":"call_1620604","name":"Read","input":{"file_path":"/tmp/2"}},
				{"type":"tool_use","id":"call_1620605","name":"Read","input":{"file_path":"/tmp/3"}},
				{"type":"tool_use","id":"call_1620606","name":"Read","input":{"file_path":"/tmp/4"}},
				{"type":"tool_use","id":"call_1620607","name":"Read","input":{"file_path":"/tmp/5"}},
				{"type":"tool_use","id":"call_1620608","name":"Read","input":{"file_path":"/tmp/6"}}
			]},
			{"role":"user","content":[
				{"type":"text","text":"Tool results follow."},
				{"type":"tool_result","tool_use_id":"call_1620608","content":"six"},
				{"type":"tool_result","tool_use_id":"call_1620605","content":"three"},
				{"type":"tool_result","tool_use_id":"call_1620603","content":"one"},
				{"type":"text","text":"Continue after reading."},
				{"type":"tool_result","tool_use_id":"call_1620607","content":"five"},
				{"type":"tool_result","tool_use_id":"call_1620604","content":"two"},
				{"type":"tool_result","tool_use_id":"call_1620606","content":"four"}
			]}
		]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("gemini-3.7-flash-high", inputJSON, false)
	parts := ojson.GetBytesNoCopy(output, "request.contents.1.parts").Array()
	if len(parts) != 8 {
		t.Fatalf("parts = %d, want eight parts; output=%s", len(parts), output)
	}
	if got := parts[0].Get("text").String(); got != "Tool results follow." {
		t.Fatalf("leading text = %q; output=%s", got, output)
	}
	for index := 0; index < 3; index++ {
		wantID := fmt.Sprintf("call_162060%d", index+3)
		if gotID := parts[index+1].Get("functionResponse.id").String(); gotID != wantID {
			t.Fatalf("functionResponse[%d].id = %q, want %q; output=%s", index+1, gotID, wantID, output)
		}
	}
	if got := parts[4].Get("text").String(); got != "Continue after reading." {
		t.Fatalf("middle text = %q; output=%s", got, output)
	}
	for index := 3; index < 6; index++ {
		wantID := fmt.Sprintf("call_162060%d", index+3)
		if gotID := parts[index+2].Get("functionResponse.id").String(); gotID != wantID {
			t.Fatalf("functionResponse[%d].id = %q, want %q; output=%s", index+2, gotID, wantID, output)
		}
	}
	if errPairing := internalsignature.ValidateGeminiFunctionCallPairing(output); errPairing != nil {
		t.Fatalf("translated parallel tool history is invalid: %v; output=%s", errPairing, output)
	}
}

func TestConvertClaudeRequestToAntigravity_ReorderThinkingAndTextBeforeFunctionCall(t *testing.T) {
	cache.ClearSignatureCache("")

	nativeSignature, _ := testAntigravityClaudeSignature(t)
	thinkingText := "Let me think about this..."

	inputJSON := []byte(`{
		"model": "claude-sonnet-4-5-thinking",
		"messages": [
			{
				"role": "user",
				"content": [{"type": "text", "text": "Hello"}]
			},
			{
				"role": "assistant",
				"content": [
					{"type": "text", "text": "Before thinking"},
						{"type": "thinking", "thinking": "` + thinkingText + `", "signature": "` + nativeSignature + `"},
					{
						"type": "tool_use",
						"id": "call_xyz",
						"name": "Bash",
						"input": {"command": "ls"}
					},
					{"type": "text", "text": "After tool call"}
				]
			}
		]
	}`)

	cache.CacheSignature("claude-sonnet-4-5-thinking", thinkingText, nativeSignature)

	output, _ := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5-thinking", inputJSON, false)
	outputStr := string(output)

	// contents.1 = assistant message (contents.0 = user)
	parts := ojson.Get(outputStr, "request.contents.1.parts").Array()
	if len(parts) != 4 {
		t.Fatalf("Expected 4 parts, got %d", len(parts))
	}

	// Order: thinking → text → text → functionCall
	if !parts[0].Get("thought").Bool() {
		t.Error("First part should be thinking")
	}
	if parts[1].Get("functionCall").Exists() || parts[1].Get("thought").Bool() {
		t.Errorf("Second part should be text, got %s", parts[1].Raw)
	}
	if parts[2].Get("functionCall").Exists() || parts[2].Get("thought").Bool() {
		t.Errorf("Third part should be text, got %s", parts[2].Raw)
	}
	if !parts[3].Get("functionCall").Exists() {
		t.Errorf("Last part should be functionCall, got %s", parts[3].Raw)
	}
}

func TestConvertClaudeRequestToAntigravity_ToolResult(t *testing.T) {
	inputJSON := []byte(`{
		"model": "claude-3-5-sonnet-20240620",
		"messages": [
			{
				"role": "assistant",
				"content": [
					{
						"type": "tool_use",
						"id": "get_weather-call-123",
						"name": "get_weather",
						"input": {"location": "Paris"}
					}
				]
			},
			{
				"role": "user",
				"content": [
					{
						"type": "tool_result",
						"tool_use_id": "get_weather-call-123",
						"content": "22C sunny"
					}
				]
			}
		]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5", inputJSON, false)
	outputStr := string(output)

	// Check function response conversion
	funcResp := ojson.Get(outputStr, "request.contents.1.parts.0.functionResponse")
	if !funcResp.Exists() {
		t.Error("functionResponse should exist")
	}
	if funcResp.Get("id").String() != "get_weather-call-123" {
		t.Errorf("Expected function id, got '%s'", funcResp.Get("id").String())
	}
	if funcResp.Get("name").String() != "get_weather" {
		t.Errorf("Expected function name 'get_weather', got '%s'", funcResp.Get("name").String())
	}
}

func TestConvertClaudeRequestToAntigravity_NonThinkingClaudePreservesToolResultAdjacency(t *testing.T) {
	inputJSON := []byte(`{
		"model":"claude-sonnet-4-5",
		"messages":[
			{"role":"assistant","content":[{"type":"tool_use","id":"call_1","name":"Read","input":{"file":"README.md"}}]},
			{"role":"user","content":[
				{"type":"text","text":"Continue after the tool result."},
				{"type":"tool_result","tool_use_id":"call_1","content":"file contents"}
			]}
		]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5", inputJSON, false)
	contents := ojson.GetBytesNoCopy(output, "request.contents").Array()
	if len(contents) != 3 {
		t.Fatalf("expected model turn, function response turn, and text turn; got %d: %s", len(contents), output)
	}
	if !ojson.GetBytesNoCopy([]byte(contents[1].Raw), "parts.0.functionResponse").Exists() {
		t.Fatalf("expected function response immediately after model turn: %s", output)
	}
	if got := ojson.GetBytesNoCopy([]byte(contents[2].Raw), "parts.0.text").String(); got != "Continue after the tool result." {
		t.Fatalf("text turn = %q, want reminder text", got)
	}
}

func TestConvertClaudeRequestToAntigravity_InterveningSystemReminderPreservesToolResultAdjacency(t *testing.T) {
	inputJSON := []byte(`{
		"model":"claude-opus-4-6-thinking",
		"messages":[
			{"role":"assistant","content":[{"type":"tool_use","id":"call_1","name":"Read","input":{"file":"README.md"}}]},
			{"role":"system","content":"System reminder instruction."},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1","content":"file contents"}]}
		]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("claude-opus-4-6-thinking", inputJSON, false)
	contents := ojson.GetBytesNoCopy(output, "request.contents").Array()
	if len(contents) != 3 {
		t.Fatalf("expected model turn, function response turn, and reminder turn; got %d: %s", len(contents), output)
	}
	if !ojson.GetBytesNoCopy([]byte(contents[1].Raw), "parts.0.functionResponse").Exists() {
		t.Fatalf("expected function response immediately after model turn: %s", output)
	}
	if got := ojson.GetBytesNoCopy([]byte(contents[2].Raw), "parts.0.text").String(); got != "<system-reminder>\nSystem reminder instruction.\n</system-reminder>" {
		t.Fatalf("text turn = %q, want reminder text", got)
	}
}

func TestConvertClaudeRequestToAntigravity_InterveningDeveloperReminderPreservesToolResultAdjacency(t *testing.T) {
	inputJSON := []byte(`{
		"model":"claude-sonnet-4-5",
		"messages":[
			{"role":"assistant","content":[{"type":"tool_use","id":"call_1","name":"Read","input":{"file":"README.md"}}]},
			{"role":"developer","content":"Developer reminder instruction."},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1","content":"file contents"}]}
		]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5", inputJSON, false)
	contents := ojson.GetBytesNoCopy(output, "request.contents").Array()
	if len(contents) != 3 {
		t.Fatalf("expected model turn, function response turn, and reminder turn; got %d: %s", len(contents), output)
	}
	if !ojson.GetBytesNoCopy([]byte(contents[1].Raw), "parts.0.functionResponse").Exists() {
		t.Fatalf("expected function response immediately after model turn: %s", output)
	}
	if got := ojson.GetBytesNoCopy([]byte(contents[2].Raw), "parts.0.text").String(); got != "<system-reminder>\nDeveloper reminder instruction.\n</system-reminder>" {
		t.Fatalf("text turn = %q, want reminder text", got)
	}
}

func TestConvertClaudeRequestToAntigravity_ParallelToolResultsAcrossMessagesPreservesToolResultAdjacency(t *testing.T) {
	inputJSON := []byte(`{
		"model":"claude-sonnet-4-5",
		"messages":[
			{"role":"assistant","content":[
				{"type":"tool_use","id":"call_1","name":"Read","input":{"file":"README.md"}},
				{"type":"tool_use","id":"call_2","name":"Write","input":{"file":"app.go"}}
			]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1","content":"readme contents"}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_2","content":"write ok"}]}
		]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5", inputJSON, false)
	contents := ojson.GetBytesNoCopy(output, "request.contents").Array()
	if len(contents) != 2 {
		t.Fatalf("expected model turn and merged function response turn; got %d: %s", len(contents), output)
	}
	parts := ojson.GetBytesNoCopy([]byte(contents[1].Raw), "parts").Array()
	if len(parts) != 2 {
		t.Fatalf("expected 2 function response parts in single user turn, got %d: %s", len(parts), contents[1].Raw)
	}
	if !parts[0].Get("functionResponse").Exists() || !parts[1].Get("functionResponse").Exists() {
		t.Fatalf("expected both parts to be functionResponse: %s", contents[1].Raw)
	}
}

func TestConvertClaudeRequestToAntigravity_ClaudeThinkingPreservesToolResultAdjacency(t *testing.T) {
	cache.ClearSignatureCache("")
	nativeSignature, antigravitySignature := testAntigravityClaudeSignature(t)
	thinkingText := "Let me check the file."
	cache.CacheSignature("claude-opus-4-6-thinking", thinkingText, nativeSignature)

	inputJSON := []byte(`{
		"model":"claude-opus-4-6-thinking",
		"messages":[
			{"role":"assistant","content":[
				{"type":"thinking","thinking":"` + thinkingText + `","signature":"` + nativeSignature + `"},
				{"type":"tool_use","id":"call_1","name":"Read","input":{"file":"README.md"}}
			]},
			{"role":"user","content":[
				{"type":"text","text":"Check details."},
				{"type":"tool_result","tool_use_id":"call_1","content":"file contents"}
			]}
		]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("claude-opus-4-6-thinking", inputJSON, false)
	contents := ojson.GetBytesNoCopy(output, "request.contents").Array()
	if len(contents) != 3 {
		t.Fatalf("expected model turn, function response turn, and text turn; got %d: %s", len(contents), output)
	}
	modelParts := ojson.GetBytesNoCopy([]byte(contents[0].Raw), "parts").Array()
	if len(modelParts) < 2 || !modelParts[0].Get("thought").Bool() {
		t.Fatalf("expected thinking block in model turn: %s", contents[0].Raw)
	}
	if modelParts[0].Get("thoughtSignature").String() != antigravitySignature {
		t.Fatalf("expected thoughtSignature %q, got %q", antigravitySignature, modelParts[0].Get("thoughtSignature").String())
	}
	if !ojson.GetBytesNoCopy([]byte(contents[1].Raw), "parts.0.functionResponse").Exists() {
		t.Fatalf("expected function response immediately after model turn: %s", output)
	}
	if got := ojson.GetBytesNoCopy([]byte(contents[2].Raw), "parts.0.text").String(); got != "Check details." {
		t.Fatalf("text turn = %q, want text", got)
	}
}

func TestConvertClaudeRequestToAntigravity_ToolResultName_TouluFormat(t *testing.T) {
	inputJSON := []byte(`{
		"model": "claude-haiku-4-5-20251001",
		"messages": [
			{
				"role": "assistant",
				"content": [
					{
						"type": "tool_use",
						"id": "toolu_tool-48fca351f12844eabf49dad8b63886d2",
						"name": "Glob",
						"input": {"pattern": "**/*.py"}
					},
					{
						"type": "tool_use",
						"id": "toolu_tool-cf2d061f75f845c49aacc18ee75ee708",
						"name": "Bash",
						"input": {"command": "ls"}
					}
				]
			},
			{
				"role": "user",
				"content": [
					{
						"type": "tool_result",
						"tool_use_id": "toolu_tool-48fca351f12844eabf49dad8b63886d2",
						"content": "file1.py\nfile2.py"
					},
					{
						"type": "tool_result",
						"tool_use_id": "toolu_tool-cf2d061f75f845c49aacc18ee75ee708",
						"content": "total 10"
					}
				]
			}
		]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("claude-haiku-4-5-20251001", inputJSON, false)
	outputStr := string(output)

	funcResp0 := ojson.Get(outputStr, "request.contents.1.parts.0.functionResponse")
	if !funcResp0.Exists() {
		t.Fatal("first functionResponse should exist")
	}
	if got := funcResp0.Get("name").String(); got != "Glob" {
		t.Errorf("Expected name 'Glob' for toolu_ format, got '%s'", got)
	}

	funcResp1 := ojson.Get(outputStr, "request.contents.1.parts.1.functionResponse")
	if !funcResp1.Exists() {
		t.Fatal("second functionResponse should exist")
	}
	if got := funcResp1.Get("name").String(); got != "Bash" {
		t.Errorf("Expected name 'Bash' for toolu_ format, got '%s'", got)
	}
}

func TestConvertClaudeRequestToAntigravity_ToolResultName_CustomFormat(t *testing.T) {
	inputJSON := []byte(`{
		"model": "claude-haiku-4-5-20251001",
		"messages": [
			{
				"role": "assistant",
				"content": [
					{
						"type": "tool_use",
						"id": "Read-1773420180464065165-1327",
						"name": "Read",
						"input": {"file_path": "/tmp/test.py"}
					}
				]
			},
			{
				"role": "user",
				"content": [
					{
						"type": "tool_result",
						"tool_use_id": "Read-1773420180464065165-1327",
						"content": "file content here"
					}
				]
			}
		]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("claude-haiku-4-5-20251001", inputJSON, false)
	outputStr := string(output)

	funcResp := ojson.Get(outputStr, "request.contents.1.parts.0.functionResponse")
	if !funcResp.Exists() {
		t.Fatal("functionResponse should exist")
	}
	if got := funcResp.Get("name").String(); got != "Read" {
		t.Errorf("Expected name 'Read', got '%s'", got)
	}
}

func TestConvertClaudeRequestToAntigravity_ToolResultName_NoMatchingToolUse_Heuristic(t *testing.T) {
	inputJSON := []byte(`{
		"model": "claude-sonnet-4-5",
		"messages": [
			{
				"role": "user",
				"content": [
					{
						"type": "tool_result",
						"tool_use_id": "get_weather-call-123",
						"content": "22C sunny"
					}
				]
			}
		]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5", inputJSON, false)
	outputStr := string(output)

	funcResp := ojson.Get(outputStr, "request.contents.0.parts.0.functionResponse")
	if !funcResp.Exists() {
		t.Fatal("functionResponse should exist")
	}
	if got := funcResp.Get("name").String(); got != "get_weather" {
		t.Errorf("Expected heuristic-derived name 'get_weather', got '%s'", got)
	}
}

func TestConvertClaudeRequestToAntigravity_ToolResultName_NoMatchingToolUse_RawID(t *testing.T) {
	inputJSON := []byte(`{
		"model": "claude-sonnet-4-5",
		"messages": [
			{
				"role": "user",
				"content": [
					{
						"type": "tool_result",
						"tool_use_id": "toolu_tool-48fca351f12844eabf49dad8b63886d2",
						"content": "result data"
					}
				]
			}
		]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5", inputJSON, false)
	outputStr := string(output)

	funcResp := ojson.Get(outputStr, "request.contents.0.parts.0.functionResponse")
	if !funcResp.Exists() {
		t.Fatal("functionResponse should exist")
	}
	got := funcResp.Get("name").String()
	if got == "" {
		t.Error("functionResponse.name must not be empty")
	}
	if got != "toolu_tool-48fca351f12844eabf49dad8b63886d2" {
		t.Errorf("Expected raw ID as last-resort name, got '%s'", got)
	}
}

func TestConvertClaudeRequestToAntigravity_ThinkingConfig(t *testing.T) {
	// Note: This test requires the model to be registered in the registry
	// with Thinking metadata. If the registry is not populated in test environment,
	// thinkingConfig won't be added. We'll test the basic structure only.
	inputJSON := []byte(`{
		"model": "claude-sonnet-4-5-thinking",
		"messages": [],
		"thinking": {
			"type": "enabled",
			"budget_tokens": 8000
		}
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5-thinking", inputJSON, false)
	outputStr := string(output)

	// Check thinking config conversion (only if model supports thinking in registry)
	thinkingConfig := ojson.Get(outputStr, "request.generationConfig.thinkingConfig")
	if thinkingConfig.Exists() {
		if thinkingConfig.Get("thinkingBudget").Int() != 8000 {
			t.Errorf("Expected thinkingBudget 8000, got %d", thinkingConfig.Get("thinkingBudget").Int())
		}
		if thinkingConfig.Get("includeThoughts").Exists() {
			t.Error("includeThoughts should be absent without explicit Claude display intent")
		}
	} else {
		t.Log("thinkingConfig not present - model may not be registered in test registry")
	}
}

func TestConvertClaudeRequestToAntigravity_ImageContent(t *testing.T) {
	inputJSON := []byte(`{
		"model": "claude-3-5-sonnet-20240620",
		"messages": [
			{
				"role": "user",
				"content": [
					{
						"type": "image",
						"source": {
							"type": "base64",
							"media_type": "image/png",
							"data": "iVBORw0KGgoAAAANSUhEUg=="
						}
					}
				]
			}
		]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5", inputJSON, false)
	outputStr := string(output)

	// Check inline data conversion
	inlineData := ojson.Get(outputStr, "request.contents.0.parts.0.inlineData")
	if !inlineData.Exists() {
		t.Error("inlineData should exist")
	}
	if inlineData.Get("mimeType").String() != "image/png" {
		t.Error("mimeType mismatch")
	}
	if !strings.Contains(inlineData.Get("data").String(), "iVBORw0KGgo") {
		t.Error("data mismatch")
	}
}

func TestConvertClaudeRequestToAntigravity_PreservesGenerationConstraints(t *testing.T) {
	inputJSON := []byte(`{
		"model": "gemini-2.5-pro",
		"max_tokens": 256,
		"stop_sequences": ["STOP_HERE"],
		"thinking": {"type": "adaptive"},
		"output_config": {
			"effort": "high",
			"format": {
				"type": "json_schema",
				"schema": {
					"type": "object",
					"properties": {"city": {"type": "string"}},
					"required": ["city"],
					"additionalProperties": false
				}
			}
		},
		"messages": [{"role": "user", "content": "Return Tokyo."}]
	}`)

	output, errConvert := ConvertClaudeRequestToAntigravity("gemini-2.5-pro", inputJSON, false)
	if errConvert != nil {
		t.Fatalf("ConvertClaudeRequestToAntigravity() error = %v", errConvert)
	}
	if got := ojson.GetBytesNoCopy(output, "request.generationConfig.maxOutputTokens").Int(); got != 256 {
		t.Errorf("request.generationConfig.maxOutputTokens = %d, want 256; output=%s", got, output)
	}
	if got := ojson.GetBytesNoCopy(output, "request.generationConfig.stopSequences.0").String(); got != "STOP_HERE" {
		t.Errorf("request.generationConfig.stopSequences[0] = %q, want STOP_HERE; output=%s", got, output)
	}
	if got := ojson.GetBytesNoCopy(output, "request.generationConfig.responseMimeType").String(); got != "application/json" {
		t.Errorf("request.generationConfig.responseMimeType = %q, want application/json; output=%s", got, output)
	}
	if got := ojson.GetBytesNoCopy(output, "request.generationConfig.responseSchema.properties.city.type").String(); got != "string" {
		t.Errorf("request.generationConfig.responseSchema.properties.city.type = %q, want string; output=%s", got, output)
	}
	if ojson.GetBytesNoCopy(output, "request.generationConfig.responseJsonSchema").Exists() {
		t.Errorf("request.generationConfig.responseJsonSchema should not exist; output=%s", output)
	}
	if got := ojson.GetBytesNoCopy(output, "request.generationConfig.thinkingConfig.thinkingLevel").String(); got != "high" {
		t.Errorf("request.generationConfig.thinkingConfig.thinkingLevel = %q, want high; output=%s", got, output)
	}
}

func TestConvertClaudeRequestToAntigravity_GenerationConfig(t *testing.T) {
	inputJSON := []byte(`{
		"model": "claude-3-5-sonnet-20240620",
		"messages": [],
		"temperature": 0.7,
		"top_p": 0.9,
		"top_k": 40,
		"max_tokens": 2000
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5", inputJSON, false)
	outputStr := string(output)

	genConfig := ojson.Get(outputStr, "request.generationConfig")
	if genConfig.Get("temperature").Float() != 0.7 {
		t.Errorf("Expected temperature 0.7, got %f", genConfig.Get("temperature").Float())
	}
	if genConfig.Get("topP").Float() != 0.9 {
		t.Errorf("Expected topP 0.9, got %f", genConfig.Get("topP").Float())
	}
	if genConfig.Get("topK").Float() != 40 {
		t.Errorf("Expected topK 40, got %f", genConfig.Get("topK").Float())
	}
	if genConfig.Get("maxOutputTokens").Float() != 2000 {
		t.Errorf("Expected maxOutputTokens 2000, got %f", genConfig.Get("maxOutputTokens").Float())
	}
}

// ============================================================================
// Trailing Unsigned Thinking Block Removal
// ============================================================================

func TestConvertClaudeRequestToAntigravity_TrailingUnsignedThinking_Removed(t *testing.T) {
	// Last assistant message ends with unsigned thinking block - should be removed
	inputJSON := []byte(`{
		"model": "claude-sonnet-4-5-thinking",
		"messages": [
			{
				"role": "user",
				"content": [{"type": "text", "text": "Hello"}]
			},
			{
				"role": "assistant",
				"content": [
					{"type": "text", "text": "Here is my answer"},
					{"type": "thinking", "thinking": "I should think more..."}
				]
			}
		]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5-thinking", inputJSON, false)
	outputStr := string(output)

	// The last part of the last assistant message should NOT be a thinking block
	lastMessageParts := ojson.Get(outputStr, "request.contents.1.parts")
	if !lastMessageParts.IsArray() {
		t.Fatal("Last message should have parts array")
	}
	parts := lastMessageParts.Array()
	if len(parts) == 0 {
		t.Fatal("Last message should have at least one part")
	}

	// The unsigned thinking should be removed, leaving only the text
	lastPart := parts[len(parts)-1]
	if lastPart.Get("thought").Bool() {
		t.Error("Trailing unsigned thinking block should be removed")
	}
}

func TestConvertClaudeRequestToAntigravity_TrailingSignedThinking_Kept(t *testing.T) {
	cache.ClearSignatureCache("")

	// Last assistant message ends with signed thinking block - should be kept
	nativeSignature, _ := testAntigravityClaudeSignature(t)
	thinkingText := "Valid thinking..."

	inputJSON := []byte(`{
		"model": "claude-sonnet-4-5-thinking",
		"messages": [
			{
				"role": "user",
				"content": [{"type": "text", "text": "Hello"}]
			},
			{
				"role": "assistant",
				"content": [
					{"type": "text", "text": "Here is my answer"},
						{"type": "thinking", "thinking": "` + thinkingText + `", "signature": "` + nativeSignature + `"}
				]
			}
		]
	}`)

	cache.CacheSignature("claude-sonnet-4-5-thinking", thinkingText, nativeSignature)

	output, _ := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5-thinking", inputJSON, false)
	outputStr := string(output)

	// The signed thinking block should be preserved
	lastMessageParts := ojson.Get(outputStr, "request.contents.1.parts")
	parts := lastMessageParts.Array()
	if len(parts) < 2 {
		t.Error("Signed thinking block should be preserved")
	}
}

func TestConvertClaudeRequestToAntigravity_MiddleUnsignedThinking_Removed(t *testing.T) {
	// Middle message has unsigned thinking - should be removed entirely
	inputJSON := []byte(`{
		"model": "claude-sonnet-4-5-thinking",
		"messages": [
			{
				"role": "assistant",
				"content": [
					{"type": "thinking", "thinking": "Middle thinking..."},
					{"type": "text", "text": "Answer"}
				]
			},
			{
				"role": "user",
				"content": [{"type": "text", "text": "Follow up"}]
			}
		]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5-thinking", inputJSON, false)
	outputStr := string(output)

	// Unsigned thinking should be removed entirely
	parts := ojson.Get(outputStr, "request.contents.0.parts").Array()
	if len(parts) != 1 {
		t.Fatalf("Expected 1 part (thinking removed), got %d", len(parts))
	}

	// Only text part should remain
	if parts[0].Get("thought").Bool() {
		t.Error("Thinking block should be removed, not preserved")
	}
	if parts[0].Get("text").String() != "Answer" {
		t.Errorf("Expected text 'Answer', got '%s'", parts[0].Get("text").String())
	}
}

// ============================================================================
// Tool + Thinking System Hint Injection
// ============================================================================

func TestConvertClaudeRequestToAntigravity_ToolAndThinking_HintInjected(t *testing.T) {
	// When both tools and thinking are enabled, hint should be injected into system instruction
	inputJSON := []byte(`{
		"model": "claude-sonnet-4-5-thinking",
		"messages": [{"role": "user", "content": [{"type": "text", "text": "Hello"}]}],
		"system": [{"type": "text", "text": "You are helpful."}],
		"tools": [
			{
				"name": "get_weather",
				"description": "Get weather",
				"input_schema": {"type": "object", "properties": {"location": {"type": "string"}}}
			}
		],
		"thinking": {"type": "enabled", "budget_tokens": 8000}
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5-thinking", inputJSON, false)
	outputStr := string(output)

	// System instruction should contain the interleaved thinking hint
	sysInstruction := ojson.Get(outputStr, "request.systemInstruction")
	if !sysInstruction.Exists() {
		t.Fatal("systemInstruction should exist")
	}

	// Check if hint is appended
	sysText := sysInstruction.Get("parts").Array()
	found := false
	for _, part := range sysText {
		if strings.Contains(part.Get("text").String(), "Interleaved thinking is enabled") {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("Interleaved thinking hint should be injected when tools and thinking are both active, got: %v", sysInstruction.Raw)
	}
}

func TestConvertClaudeRequestToAntigravity_ToolsOnly_NoHint(t *testing.T) {
	// When only tools are present (no thinking), hint should NOT be injected
	inputJSON := []byte(`{
		"model": "claude-sonnet-4-5",
		"messages": [{"role": "user", "content": [{"type": "text", "text": "Hello"}]}],
		"system": [{"type": "text", "text": "You are helpful."}],
		"tools": [
			{
				"name": "get_weather",
				"description": "Get weather",
				"input_schema": {"type": "object", "properties": {"location": {"type": "string"}}}
			}
		]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5", inputJSON, false)
	outputStr := string(output)

	// System instruction should NOT contain the hint
	sysInstruction := ojson.Get(outputStr, "request.systemInstruction")
	if sysInstruction.Exists() {
		for _, part := range sysInstruction.Get("parts").Array() {
			if strings.Contains(part.Get("text").String(), "Interleaved thinking is enabled") {
				t.Error("Hint should NOT be injected when only tools are present (no thinking)")
			}
		}
	}
}

func TestConvertClaudeRequestToAntigravity_ThinkingOnly_NoHint(t *testing.T) {
	// When only thinking is enabled (no tools), hint should NOT be injected
	inputJSON := []byte(`{
		"model": "claude-sonnet-4-5-thinking",
		"messages": [{"role": "user", "content": [{"type": "text", "text": "Hello"}]}],
		"system": [{"type": "text", "text": "You are helpful."}],
		"thinking": {"type": "enabled", "budget_tokens": 8000}
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5-thinking", inputJSON, false)
	outputStr := string(output)

	// System instruction should NOT contain the hint (no tools)
	sysInstruction := ojson.Get(outputStr, "request.systemInstruction")
	if sysInstruction.Exists() {
		for _, part := range sysInstruction.Get("parts").Array() {
			if strings.Contains(part.Get("text").String(), "Interleaved thinking is enabled") {
				t.Error("Hint should NOT be injected when only thinking is present (no tools)")
			}
		}
	}
}

func TestConvertClaudeRequestToAntigravity_ToolResultNoContent(t *testing.T) {
	// Bug repro: tool_result with no content field produces invalid JSON
	inputJSON := []byte(`{
		"model": "claude-opus-4-6-thinking",
		"messages": [
			{
				"role": "assistant",
				"content": [
					{
						"type": "tool_use",
						"id": "MyTool-123-456",
						"name": "MyTool",
						"input": {"key": "value"}
					}
				]
			},
			{
				"role": "user",
				"content": [
					{
						"type": "tool_result",
						"tool_use_id": "MyTool-123-456"
					}
				]
			}
		]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("claude-opus-4-6-thinking", inputJSON, true)
	outputStr := string(output)

	if !ojson.Valid(outputStr) {
		t.Errorf("Result is not valid JSON:\n%s", outputStr)
	}

	// Verify the functionResponse has a valid result value
	fr := ojson.Get(outputStr, "request.contents.1.parts.0.functionResponse.response.output")
	if !fr.Exists() {
		t.Error("functionResponse.response.output should exist")
	}
}

func TestConvertClaudeRequestToAntigravity_ToolResultNullContent(t *testing.T) {
	// Bug repro: tool_result with null content produces invalid JSON
	inputJSON := []byte(`{
		"model": "claude-opus-4-6-thinking",
		"messages": [
			{
				"role": "assistant",
				"content": [
					{
						"type": "tool_use",
						"id": "MyTool-123-456",
						"name": "MyTool",
						"input": {"key": "value"}
					}
				]
			},
			{
				"role": "user",
				"content": [
					{
						"type": "tool_result",
						"tool_use_id": "MyTool-123-456",
						"content": null
					}
				]
			}
		]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("claude-opus-4-6-thinking", inputJSON, true)
	outputStr := string(output)

	if !ojson.Valid(outputStr) {
		t.Errorf("Result is not valid JSON:\n%s", outputStr)
	}
}

func TestConvertClaudeRequestToAntigravity_ToolResultWithImage(t *testing.T) {
	// tool_result with array content containing text + image should place
	// image data inside functionResponse.parts as inlineData, not as a
	// sibling part in the outer content (to avoid base64 context bloat).
	inputJSON := []byte(`{
		"model": "claude-3-5-sonnet-20240620",
		"messages": [
			{
				"role": "user",
				"content": [
					{
						"type": "tool_result",
						"tool_use_id": "Read-123-456",
						"content": [
							{
								"type": "text",
								"text": "File content here"
							},
							{
								"type": "image",
								"source": {
									"type": "base64",
									"media_type": "image/png",
									"data": "iVBORw0KGgoAAAANSUhEUg=="
								}
							}
						]
					}
				]
			}
		]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5", inputJSON, false)
	outputStr := string(output)

	if !ojson.Valid(outputStr) {
		t.Fatalf("Result is not valid JSON:\n%s", outputStr)
	}

	// Image should be inside functionResponse.parts, not as outer sibling part
	funcResp := ojson.Get(outputStr, "request.contents.0.parts.0.functionResponse")
	if !funcResp.Exists() {
		t.Fatal("functionResponse should exist")
	}

	// Text content should be in response.output
	resultText := funcResp.Get("response.result.text").String()
	if resultText != "File content here" {
		t.Errorf("Expected response.result.text = 'File content here', got '%s'", resultText)
	}

	// Image should be in functionResponse.parts[0].inlineData
	inlineData := funcResp.Get("parts.0.inlineData")
	if !inlineData.Exists() {
		t.Fatal("functionResponse.parts[0].inlineData should exist")
	}
	if inlineData.Get("mimeType").String() != "image/png" {
		t.Errorf("Expected mimeType 'image/png', got '%s'", inlineData.Get("mimeType").String())
	}
	if !strings.Contains(inlineData.Get("data").String(), "iVBORw0KGgo") {
		t.Error("data mismatch")
	}

	// Image should NOT be in outer parts (only functionResponse part should exist)
	outerParts := ojson.Get(outputStr, "request.contents.0.parts")
	if outerParts.IsArray() && len(outerParts.Array()) > 1 {
		t.Errorf("Expected only 1 outer part (functionResponse), got %d", len(outerParts.Array()))
	}
}

func TestConvertClaudeRequestToAntigravity_ToolResultWithSingleImage(t *testing.T) {
	// tool_result with single image object as content should place
	// image data inside functionResponse.parts, not as outer sibling part.
	inputJSON := []byte(`{
		"model": "claude-3-5-sonnet-20240620",
		"messages": [
			{
				"role": "user",
				"content": [
					{
						"type": "tool_result",
						"tool_use_id": "Read-789-012",
						"content": {
							"type": "image",
							"source": {
								"type": "base64",
								"media_type": "image/jpeg",
								"data": "/9j/4AAQSkZJRgABAQ=="
							}
						}
					}
				]
			}
		]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5", inputJSON, false)
	outputStr := string(output)

	if !ojson.Valid(outputStr) {
		t.Fatalf("Result is not valid JSON:\n%s", outputStr)
	}

	funcResp := ojson.Get(outputStr, "request.contents.0.parts.0.functionResponse")
	if !funcResp.Exists() {
		t.Fatal("functionResponse should exist")
	}

	// response.output should be empty (image only)
	if funcResp.Get("response.output").String() != "" {
		t.Errorf("Expected empty response.output for image-only content, got '%s'", funcResp.Get("response.output").String())
	}

	// Image should be in functionResponse.parts[0].inlineData
	inlineData := funcResp.Get("parts.0.inlineData")
	if !inlineData.Exists() {
		t.Fatal("functionResponse.parts[0].inlineData should exist")
	}
	if inlineData.Get("mimeType").String() != "image/jpeg" {
		t.Errorf("Expected mimeType 'image/jpeg', got '%s'", inlineData.Get("mimeType").String())
	}

	// Image should NOT be in outer parts
	outerParts := ojson.Get(outputStr, "request.contents.0.parts")
	if outerParts.IsArray() && len(outerParts.Array()) > 1 {
		t.Errorf("Expected only 1 outer part, got %d", len(outerParts.Array()))
	}
}

func TestConvertClaudeRequestToAntigravity_ToolResultWithMultipleImagesAndTexts(t *testing.T) {
	// tool_result with array content: 2 text items + 2 images
	// All images go into functionResponse.parts, texts into response.output array
	inputJSON := []byte(`{
		"model": "claude-3-5-sonnet-20240620",
		"messages": [
			{
				"role": "user",
				"content": [
					{
						"type": "tool_result",
						"tool_use_id": "Multi-001",
						"content": [
							{"type": "text", "text": "First text"},
							{
								"type": "image",
								"source": {"type": "base64", "media_type": "image/png", "data": "AAAA"}
							},
							{"type": "text", "text": "Second text"},
							{
								"type": "image",
								"source": {"type": "base64", "media_type": "image/jpeg", "data": "BBBB"}
							}
						]
					}
				]
			}
		]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5", inputJSON, false)
	outputStr := string(output)

	if !ojson.Valid(outputStr) {
		t.Fatalf("Result is not valid JSON:\n%s", outputStr)
	}

	funcResp := ojson.Get(outputStr, "request.contents.0.parts.0.functionResponse")
	if !funcResp.Exists() {
		t.Fatal("functionResponse should exist")
	}

	// Multiple text items => response.output is an array
	resultArr := funcResp.Get("response.result")
	if !resultArr.IsArray() {
		t.Fatalf("Expected response.result to be an array, got: %s", resultArr.Raw)
	}
	results := resultArr.Array()
	if len(results) != 2 {
		t.Fatalf("Expected 2 result items, got %d", len(results))
	}

	// Both images should be in functionResponse.parts
	imgParts := funcResp.Get("parts").Array()
	if len(imgParts) != 2 {
		t.Fatalf("Expected 2 image parts in functionResponse.parts, got %d", len(imgParts))
	}
	if imgParts[0].Get("inlineData.mimeType").String() != "image/png" {
		t.Errorf("Expected first image mimeType 'image/png', got '%s'", imgParts[0].Get("inlineData.mimeType").String())
	}
	if imgParts[0].Get("inlineData.data").String() != "AAAA" {
		t.Errorf("Expected first image data 'AAAA', got '%s'", imgParts[0].Get("inlineData.data").String())
	}
	if imgParts[1].Get("inlineData.mimeType").String() != "image/jpeg" {
		t.Errorf("Expected second image mimeType 'image/jpeg', got '%s'", imgParts[1].Get("inlineData.mimeType").String())
	}
	if imgParts[1].Get("inlineData.data").String() != "BBBB" {
		t.Errorf("Expected second image data 'BBBB', got '%s'", imgParts[1].Get("inlineData.data").String())
	}

	// Only 1 outer part (the functionResponse itself)
	outerParts := ojson.Get(outputStr, "request.contents.0.parts").Array()
	if len(outerParts) != 1 {
		t.Errorf("Expected 1 outer part, got %d", len(outerParts))
	}
}

func TestConvertClaudeRequestToAntigravity_ToolResultWithOnlyMultipleImages(t *testing.T) {
	// tool_result with only images (no text) — response.output should be empty string
	inputJSON := []byte(`{
		"model": "claude-3-5-sonnet-20240620",
		"messages": [
			{
				"role": "user",
				"content": [
					{
						"type": "tool_result",
						"tool_use_id": "ImgOnly-001",
						"content": [
							{
								"type": "image",
								"source": {"type": "base64", "media_type": "image/png", "data": "PNG1"}
							},
							{
								"type": "image",
								"source": {"type": "base64", "media_type": "image/gif", "data": "GIF1"}
							}
						]
					}
				]
			}
		]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5", inputJSON, false)
	outputStr := string(output)

	if !ojson.Valid(outputStr) {
		t.Fatalf("Result is not valid JSON:\n%s", outputStr)
	}

	funcResp := ojson.Get(outputStr, "request.contents.0.parts.0.functionResponse")
	if !funcResp.Exists() {
		t.Fatal("functionResponse should exist")
	}

	// No text => response.output should be empty string
	if funcResp.Get("response.output").String() != "" {
		t.Errorf("Expected empty response.output, got '%s'", funcResp.Get("response.output").String())
	}

	// Both images in functionResponse.parts
	imgParts := funcResp.Get("parts").Array()
	if len(imgParts) != 2 {
		t.Fatalf("Expected 2 image parts, got %d", len(imgParts))
	}
	if imgParts[0].Get("inlineData.mimeType").String() != "image/png" {
		t.Error("first image mimeType mismatch")
	}
	if imgParts[1].Get("inlineData.mimeType").String() != "image/gif" {
		t.Error("second image mimeType mismatch")
	}

	// Only 1 outer part
	outerParts := ojson.Get(outputStr, "request.contents.0.parts").Array()
	if len(outerParts) != 1 {
		t.Errorf("Expected 1 outer part, got %d", len(outerParts))
	}
}

func TestConvertClaudeRequestToAntigravity_ToolResultImageNotBase64(t *testing.T) {
	// image with source.type != "base64" should be treated as non-image (falls through)
	inputJSON := []byte(`{
		"model": "claude-3-5-sonnet-20240620",
		"messages": [
			{
				"role": "user",
				"content": [
					{
						"type": "tool_result",
						"tool_use_id": "NotB64-001",
						"content": [
							{"type": "text", "text": "some output"},
							{
								"type": "image",
								"source": {"type": "url", "url": "https://example.com/img.png"}
							}
						]
					}
				]
			}
		]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5", inputJSON, false)
	outputStr := string(output)

	if !ojson.Valid(outputStr) {
		t.Fatalf("Result is not valid JSON:\n%s", outputStr)
	}

	funcResp := ojson.Get(outputStr, "request.contents.0.parts.0.functionResponse")
	if !funcResp.Exists() {
		t.Fatal("functionResponse should exist")
	}

	// Non-base64 image is treated as non-image, so it goes into the filtered results
	// along with the text item. Since there are 2 non-image items, result is array.
	resultArr := funcResp.Get("response.result")
	if !resultArr.IsArray() {
		t.Fatalf("Expected response.result to be an array (2 non-image items), got: %s", resultArr.Raw)
	}
	results := resultArr.Array()
	if len(results) != 2 {
		t.Fatalf("Expected 2 result items, got %d", len(results))
	}

	// No functionResponse.parts (no base64 images collected)
	if funcResp.Get("parts").Exists() {
		t.Error("functionResponse.parts should NOT exist when no base64 images")
	}
}

func TestConvertClaudeRequestToAntigravity_ToolResultImageMissingData(t *testing.T) {
	// image with source.type=base64 but missing data field
	inputJSON := []byte(`{
		"model": "claude-3-5-sonnet-20240620",
		"messages": [
			{
				"role": "user",
				"content": [
					{
						"type": "tool_result",
						"tool_use_id": "NoData-001",
						"content": [
							{"type": "text", "text": "output"},
							{
								"type": "image",
								"source": {"type": "base64", "media_type": "image/png"}
							}
						]
					}
				]
			}
		]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5", inputJSON, false)
	outputStr := string(output)

	if !ojson.Valid(outputStr) {
		t.Fatalf("Result is not valid JSON:\n%s", outputStr)
	}

	funcResp := ojson.Get(outputStr, "request.contents.0.parts.0.functionResponse")
	if !funcResp.Exists() {
		t.Fatal("functionResponse should exist")
	}

	// Incomplete base64 image (missing data) must be skipped instead of emitting malformed inlineData.
	if funcResp.Get("parts").Exists() {
		t.Fatalf("Expected functionResponse.parts to be omitted for image missing data, got %s", funcResp.Get("parts").Raw)
	}
	if got := funcResp.Get("response.result.text").String(); got != "output" {
		t.Fatalf("Expected response.result.text = 'output', got %q (raw=%s)", got, funcResp.Get("response").Raw)
	}
}

func TestConvertClaudeRequestToAntigravity_ToolResultImageMissingMediaType(t *testing.T) {
	const input = `{
		"model": "claude-3-5-sonnet-20240620",
		"messages": [
			{
				"role": "user",
				"content": [
					{
						"type": "tool_result",
						"tool_use_id": "NoMime-001",
						"content": [
							{"type": "text", "text": "output"},
							{
								"type": "image",
								"source": {"type": "base64", "data": "AAAA"}
							}
						]
					}
				]
			}
		]
	}`

	output, errConvert := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5", []byte(input), false)
	assertAntigravityClaudeMissingMIME(t, output, errConvert)

	const png = "iVBORw0KGgo="
	valid := strings.Replace(input, `"data": "AAAA"`, `"media_type": "image/png", "data": "`+png+`"`, 1)
	output, errConvert = ConvertClaudeRequestToAntigravity("claude-sonnet-4-5", []byte(valid), false)
	if errConvert != nil || !ojson.ValidBytes(output) {
		t.Fatalf("valid image was rejected: %v; body=%s", errConvert, output)
	}
	funcResp := ojson.GetBytesNoCopy(output, "request.contents.0.parts.0.functionResponse")
	if funcResp.Get("response.result.text").String() != "output" || strings.Contains(funcResp.Get("response").Raw, png) {
		t.Fatalf("tool text or separation from inline data was lost: %s", output)
	}
	if media := funcResp.Get("parts.0.inlineData"); media.Get("mimeType").String() != "image/png" || media.Get("data").String() != png {
		t.Fatalf("tool image was not preserved: %s", output)
	}
}

func assertAntigravityClaudeMissingMIME(t *testing.T, output []byte, err error) {
	t.Helper()
	var unsupported *translatorcommon.UnsupportedPartError
	if !errors.As(err, &unsupported) || unsupported.StatusCode() != 400 || !unsupported.IsRequestScoped() ||
		!strings.Contains(unsupported.Error(), "requires a valid MIME type") || len(output) != 0 {
		t.Fatalf("expected request-scoped HTTP 400 with a missing MIME diagnostic and no payload, got %v; body=%s", err, output)
	}
}

func TestConvertClaudeRequestToAntigravity_BypassMode_DropsRedactedThinkingBlocks(t *testing.T) {
	cache.ClearSignatureCache("")
	previous := cache.SignatureCacheEnabled()
	cache.SetSignatureCacheEnabled(false)
	t.Cleanup(func() {
		cache.SetSignatureCacheEnabled(previous)
		cache.ClearSignatureCache("")
	})

	validSignature := testAnthropicNativeSignature(t)

	inputJSON := []byte(`{
		"model": "claude-opus-4-6",
		"messages": [
			{
				"role": "user",
				"content": [{"type": "text", "text": "Hello"}]
			},
			{
				"role": "assistant",
				"content": [
					{"type": "thinking", "thinking": "", "signature": "` + validSignature + `"},
					{"type": "text", "text": "I can help with that."}
				]
			},
			{
				"role": "user",
				"content": [{"type": "text", "text": "Follow up question"}]
			}
		],
		"thinking": {"type": "enabled", "budget_tokens": 10000}
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("claude-opus-4-6", inputJSON, false)

	assistantParts := ojson.GetBytesNoCopy(output, "request.contents.1.parts").Array()
	if len(assistantParts) != 1 {
		t.Fatalf("Expected 1 part (redacted thinking dropped), got %d: %s",
			len(assistantParts), ojson.GetBytesNoCopy(output, "request.contents.1.parts").Raw)
	}
	if assistantParts[0].Get("thought").Bool() {
		t.Fatal("Redacted thinking block with empty text should be dropped")
	}
	if assistantParts[0].Get("text").String() != "I can help with that." {
		t.Fatalf("Expected text part preserved, got: %s", assistantParts[0].Raw)
	}
}

func TestConvertClaudeRequestToAntigravity_BypassMode_DropsWrappedRedactedThinking(t *testing.T) {
	cache.ClearSignatureCache("")
	previous := cache.SignatureCacheEnabled()
	cache.SetSignatureCacheEnabled(false)
	t.Cleanup(func() {
		cache.SetSignatureCacheEnabled(previous)
		cache.ClearSignatureCache("")
	})

	_, validSignature := testAntigravityClaudeSignature(t)

	inputJSON := []byte(`{
		"model": "claude-sonnet-4-6",
		"messages": [
			{
				"role": "user",
				"content": [{"type": "text", "text": "Test user message"}]
			},
			{
				"role": "assistant",
				"content": [
					{"type": "thinking", "thinking": {"cache_control": {"type": "ephemeral"}}, "signature": "` + validSignature + `"},
					{"type": "text", "text": "Answer"}
				]
			},
			{
				"role": "user",
				"content": [{"type": "text", "text": "Follow up"}]
			}
		],
		"thinking": {"type": "enabled", "budget_tokens": 8000}
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("claude-sonnet-4-6", inputJSON, false)

	assistantParts := ojson.GetBytesNoCopy(output, "request.contents.1.parts").Array()
	if len(assistantParts) != 1 {
		t.Fatalf("Expected 1 part (wrapped redacted thinking dropped), got %d: %s",
			len(assistantParts), ojson.GetBytesNoCopy(output, "request.contents.1.parts").Raw)
	}
	if assistantParts[0].Get("text").String() != "Answer" {
		t.Fatalf("Expected text part preserved, got: %s", assistantParts[0].Raw)
	}
	if assistantParts[0].Get("thoughtSignature").Exists() {
		t.Fatalf("Wrapped redacted Claude signature must not move to text: %s", assistantParts[0].Raw)
	}
}

func TestConvertClaudeRequestToAntigravity_BypassMode_DropsWrappedRedactedThinkingBeforeTool(t *testing.T) {
	cache.ClearSignatureCache("")
	previous := cache.SignatureCacheEnabled()
	cache.SetSignatureCacheEnabled(false)
	t.Cleanup(func() {
		cache.SetSignatureCacheEnabled(previous)
		cache.ClearSignatureCache("")
	})

	_, validSignature := testAntigravityClaudeSignature(t)
	inputJSON := []byte(`{
		"model": "claude-sonnet-4-6",
		"messages": [{
			"role": "assistant",
			"content": [
				{"type": "thinking", "thinking": "", "signature": "` + validSignature + `"},
				{"type": "tool_use", "id": "tool-1", "name": "run", "input": {"command": "true"}}
			]
		}]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("claude-sonnet-4-6", inputJSON, false)
	toolPart := ojson.GetBytesNoCopy(output, "request.contents.0.parts.0")
	if !toolPart.Get("functionCall").Exists() {
		t.Fatalf("Expected tool part preserved: %s", output)
	}
	if toolPart.Get("thoughtSignature").Exists() {
		t.Fatalf("Wrapped redacted Claude signature must not move to tool: %s", toolPart.Raw)
	}
}

func TestConvertClaudeRequestToAntigravity_BypassMode_KeepsNonEmptyThinking(t *testing.T) {
	cache.ClearSignatureCache("")
	previous := cache.SignatureCacheEnabled()
	cache.SetSignatureCacheEnabled(false)
	t.Cleanup(func() {
		cache.SetSignatureCacheEnabled(previous)
		cache.ClearSignatureCache("")
	})

	validSignature := testAnthropicNativeSignature(t)

	inputJSON := []byte(`{
		"model": "claude-opus-4-6",
		"messages": [
			{
				"role": "user",
				"content": [{"type": "text", "text": "Hello"}]
			},
			{
				"role": "assistant",
				"content": [
					{"type": "thinking", "thinking": "Let me reason about this carefully...", "signature": "` + validSignature + `"},
					{"type": "text", "text": "Here is my answer."}
				]
			}
		],
		"thinking": {"type": "enabled", "budget_tokens": 10000}
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("claude-opus-4-6", inputJSON, false)

	assistantParts := ojson.GetBytesNoCopy(output, "request.contents.1.parts").Array()
	if len(assistantParts) != 2 {
		t.Fatalf("Expected 2 parts (thinking + text), got %d", len(assistantParts))
	}
	if !assistantParts[0].Get("thought").Bool() {
		t.Fatal("First part should be a thought block")
	}
	if assistantParts[0].Get("text").String() != "Let me reason about this carefully..." {
		t.Fatalf("Thinking text mismatch, got: %s", assistantParts[0].Get("text").String())
	}
	if assistantParts[1].Get("text").String() != "Here is my answer." {
		t.Fatalf("Text part mismatch, got: %s", assistantParts[1].Raw)
	}
}

func TestConvertClaudeRequestToAntigravity_BypassMode_MultiTurnRedactedThinking(t *testing.T) {
	cache.ClearSignatureCache("")
	previous := cache.SignatureCacheEnabled()
	cache.SetSignatureCacheEnabled(false)
	t.Cleanup(func() {
		cache.SetSignatureCacheEnabled(previous)
		cache.ClearSignatureCache("")
	})

	sig := testAnthropicNativeSignature(t)

	inputJSON := []byte(`{
		"model": "claude-opus-4-6",
		"messages": [
			{"role": "user", "content": [{"type": "text", "text": "First question"}]},
			{
				"role": "assistant",
				"content": [
					{"type": "thinking", "thinking": "", "signature": "` + sig + `"},
					{"type": "text", "text": "First answer"},
					{"type": "tool_use", "id": "Bash-123-456", "name": "Bash", "input": {"command": "ls"}}
				]
			},
			{
				"role": "user",
				"content": [
					{"type": "tool_result", "tool_use_id": "Bash-123-456", "content": "file1.txt\nfile2.txt"}
				]
			},
			{
				"role": "assistant",
				"content": [
					{"type": "thinking", "thinking": "", "signature": "` + sig + `"},
					{"type": "text", "text": "Here are the files."}
				]
			},
			{"role": "user", "content": [{"type": "text", "text": "Thanks"}]}
		],
		"thinking": {"type": "enabled", "budget_tokens": 10000}
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("claude-opus-4-6", inputJSON, false)

	if !ojson.ValidBytes(output) {
		t.Fatalf("Output is not valid JSON: %s", string(output))
	}

	firstAssistantParts := ojson.GetBytesNoCopy(output, "request.contents.1.parts").Array()
	for _, p := range firstAssistantParts {
		if p.Get("thought").Bool() {
			t.Fatal("Redacted thinking should be dropped from first assistant message")
		}
	}
	hasText := false
	hasFC := false
	for _, p := range firstAssistantParts {
		if p.Get("text").String() == "First answer" {
			hasText = true
		}
		if p.Get("functionCall").Exists() {
			hasFC = true
		}
	}
	if !hasText || !hasFC {
		t.Fatalf("First assistant should have text + functionCall, got: %s",
			ojson.GetBytesNoCopy(output, "request.contents.1.parts").Raw)
	}

	secondAssistantParts := ojson.GetBytesNoCopy(output, "request.contents.3.parts").Array()
	for _, p := range secondAssistantParts {
		if p.Get("thought").Bool() {
			t.Fatal("Redacted thinking should be dropped from second assistant message")
		}
	}
	if len(secondAssistantParts) != 1 || secondAssistantParts[0].Get("text").String() != "Here are the files." {
		t.Fatalf("Second assistant should have only text part, got: %s",
			ojson.GetBytesNoCopy(output, "request.contents.3.parts").Raw)
	}
}

func TestConvertClaudeRequestToAntigravity_ToolAndThinking_NoExistingSystem(t *testing.T) {
	// When tools + thinking but no system instruction, should create one with hint
	inputJSON := []byte(`{
		"model": "claude-sonnet-4-5-thinking",
		"messages": [{"role": "user", "content": [{"type": "text", "text": "Hello"}]}],
		"tools": [
			{
				"name": "get_weather",
				"description": "Get weather",
				"input_schema": {"type": "object", "properties": {"location": {"type": "string"}}}
			}
		],
		"thinking": {"type": "enabled", "budget_tokens": 8000}
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5-thinking", inputJSON, false)
	outputStr := string(output)

	// System instruction should be created with hint
	sysInstruction := ojson.Get(outputStr, "request.systemInstruction")
	if !sysInstruction.Exists() {
		t.Fatal("systemInstruction should be created when tools + thinking are active")
	}

	sysText := sysInstruction.Get("parts").Array()
	found := false
	for _, part := range sysText {
		if strings.Contains(part.Get("text").String(), "Interleaved thinking is enabled") {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("Interleaved thinking hint should be in created systemInstruction, got: %v", sysInstruction.Raw)
	}
}

// TestConvertClaudeRequestToAntigravityStripsPropertyNames covers the reported ingress route: a
// Claude Messages request carrying MCP-style tool schemas. The private Gemini backend rejects the
// standard JSON Schema keyword "propertyNames" with an unknown-field 400 before inference, so it
// must not survive translation. Both reported nestings are exercised, including the one where the
// keyword sits inside a property that is itself named "properties".
func TestConvertClaudeRequestToAntigravityStripsPropertyNames(t *testing.T) {
	inputJSON := []byte(`{
		"model": "claude-sonnet-4-5",
		"messages": [{"role": "user", "content": "hi"}],
		"tools": [
			{
				"name": "notion-create-pages",
				"input_schema": {
					"type": "object",
					"properties": {
						"records": {
							"type": "array",
							"items": {
								"type": "object",
								"properties": {"name": {"type": "string"}},
								"propertyNames": {"type": "string"}
							}
						}
					}
				}
			},
			{
				"name": "notion-update-page",
				"input_schema": {
					"type": "object",
					"properties": {
						"properties": {"type": "object", "propertyNames": {"type": "string"}}
					}
				}
			}
		]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5", inputJSON, false)

	decls := ojson.GetBytesNoCopy(output, "request.tools.0.functionDeclarations")
	if !decls.IsArray() || len(decls.Array()) != 2 {
		t.Fatalf("expected two function declarations, got: %s", decls.Raw)
	}
	if strings.Contains(decls.Raw, `"propertyNames"`) {
		t.Errorf("propertyNames survived translation: %s", decls.Raw)
	}
	// The declarations must still be usable, not emptied out by the cleaning.
	if !decls.Get("0.parametersJsonSchema.properties.records.items.properties.name").Exists() {
		t.Errorf("array item property was lost: %s", decls.Get("0").Raw)
	}
	if !decls.Get("1.parametersJsonSchema.properties.properties").Exists() {
		t.Errorf("property named properties was lost: %s", decls.Get("1").Raw)
	}
}

func TestConvertClaudeRequestToAntigravityToolChoiceNoneOmitsTools(t *testing.T) {
	for _, tc := range []struct {
		name       string
		toolChoice string
	}{
		{name: "string none", toolChoice: `"none"`},
		{name: "object none", toolChoice: `{"type":"none"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inputJSON := []byte(`{
				"model":"claude-sonnet-4-5",
				"messages":[{"role":"user","content":"hi"}],
				"tools":[{"name":"get_weather","description":"Get weather","input_schema":{"type":"object"}}],
				"tool_choice":` + tc.toolChoice + `
			}`)
			out, _ := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5", inputJSON, false)
			if got := ojson.GetBytesNoCopy(out, "request.toolConfig.functionCallingConfig.mode").String(); got != "NONE" {
				t.Fatalf("expected mode NONE, got %q", got)
			}
			if ojson.GetBytesNoCopy(out, "request.tools").Exists() {
				t.Fatalf("expected request.tools to be omitted, got %s", ojson.GetBytesNoCopy(out, "request.tools").Raw)
			}
		})
	}
}

func TestConvertClaudeRequestToAntigravityToolChoiceNoneOmitsInterleavedThinkingHint(t *testing.T) {
	for _, tc := range []struct {
		name       string
		toolChoice string
	}{
		{name: "string none", toolChoice: `"none"`},
		{name: "object none", toolChoice: `{"type":"none"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inputJSON := []byte(`{
				"model":"claude-sonnet-4-5-thinking",
				"messages":[{"role":"user","content":"Answer without calling tools."}],
				"tools":[{"name":"get_weather","description":"Get weather","input_schema":{"type":"object"}}],
				"tool_choice":` + tc.toolChoice + `,
				"thinking":{"type":"enabled","budget_tokens":1024}
			}`)
			out, _ := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5-thinking", inputJSON, false)
			if got := ojson.GetBytesNoCopy(out, "request.toolConfig.functionCallingConfig.mode").String(); got != "NONE" {
				t.Fatalf("expected mode NONE, got %q", got)
			}
			if ojson.GetBytesNoCopy(out, "request.tools").Exists() {
				t.Fatalf("expected request.tools to be omitted, got %s", ojson.GetBytesNoCopy(out, "request.tools").Raw)
			}
			sysInstr := ojson.GetBytesNoCopy(out, "request.systemInstruction").Raw
			if strings.Contains(sysInstr, "Interleaved thinking is enabled") {
				t.Fatalf("expected interleaved thinking hint to be omitted when tool_choice is none, got systemInstruction: %s", sysInstr)
			}
		})
	}
}

func TestConvertClaudeRequestToAntigravity_FunctionResponseJSONRef(t *testing.T) {
	inputJSON := []byte(`{
		"model": "claude-sonnet-4-5",
		"messages": [
			{
				"role": "assistant",
				"content": [
					{"type": "tool_use", "id": "toolu_schema_1", "name": "get_schema", "input": {}}
				]
			},
			{
				"role": "user",
				"content": [
					{
						"type": "tool_result",
						"tool_use_id": "toolu_schema_1",
						"content": {
							"schema": {
								"$ref": "#/components/schemas/ErrorModel"
							}
						}
					}
				]
			}
		]
	}`)

	output, _ := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5", inputJSON, false)
	result := ojson.GetBytesNoCopy(output, "request.contents.1.parts.0.functionResponse.response.output")
	if result.Type != ojson.String {
		t.Fatalf("expected functionResponse.response.output to be string, got %s (raw: %s)", result.Type, result.Raw)
	}
	if !strings.Contains(result.String(), "#/components/schemas/ErrorModel") {
		t.Fatalf("expected result to contain ref target, got %q", result.String())
	}
}

func TestConvertClaudeRequestToAntigravity_PreservesToolResultErrors(t *testing.T) {
	tests := []struct {
		name         string
		fields       string
		wantResponse string
		wantImage    bool
	}{
		{
			name:         "success_without_flag",
			fields:       `"content":"permission denied"`,
			wantResponse: `{"output":"permission denied"}`,
		},
		{
			name:         "explicit_success",
			fields:       `"is_error":false,"content":{"ok":true}`,
			wantResponse: `{"result":{"ok":true}}`,
		},
		{
			name:         "non_bool_is_error_string_treated_as_success",
			fields:       `"is_error":"true","content":"permission denied"`,
			wantResponse: `{"output":"permission denied"}`,
		},
		{
			name:         "non_bool_is_error_number_treated_as_success",
			fields:       `"is_error":1,"content":"permission denied"`,
			wantResponse: `{"output":"permission denied"}`,
		},
		{
			name:         "failed_string",
			fields:       `"is_error":true,"content":"permission denied"`,
			wantResponse: `{"error":"permission denied"}`,
		},
		{
			name:         "failed_structured_result",
			fields:       `"is_error":true,"content":{"code":"EACCES","retryable":false}`,
			wantResponse: `{"error":{"code":"EACCES","retryable":false}}`,
		},
		{
			name:         "failed_text_and_image",
			fields:       `"is_error":true,"content":[{"type":"text","text":"permission denied"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"aGVsbG8="}}]`,
			wantResponse: `{"error":{"type":"text","text":"permission denied"}}`,
			wantImage:    true,
		},
		{
			name:         "failed_image_only_array",
			fields:       `"is_error":true,"content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"aGVsbG8="}}]`,
			wantResponse: `{"error":""}`,
			wantImage:    true,
		},
		{
			name:         "failed_single_image_object",
			fields:       `"is_error":true,"content":{"type":"image","source":{"type":"base64","media_type":"image/png","data":"aGVsbG8="}}`,
			wantResponse: `{"error":""}`,
			wantImage:    true,
		},
		{
			name:         "failed_multiple_blocks",
			fields:       `"is_error":true,"content":[{"type":"text","text":"first"},{"type":"text","text":"second"}]`,
			wantResponse: `{"error":[{"type":"text","text":"first"},{"type":"text","text":"second"}]}`,
		},
		{
			name:         "failed_without_content",
			fields:       `"is_error":true`,
			wantResponse: `{"error":""}`,
		},
		{
			name:         "failed_schema_ref_remains_opaque",
			fields:       `"is_error":true,"content":{"$ref":"#/definitions/Error"}`,
			wantResponse: `{"error":"{\"$ref\":\"#/definitions/Error\"}"}`,
		},
	}

	for _, stream := range []bool{false, true} {
		for _, tt := range tests {
			t.Run(fmt.Sprintf("stream=%t/%s", stream, tt.name), func(t *testing.T) {
				input := []byte(fmt.Sprintf(`{"model":"claude-sonnet-4-5","messages":[
					{"role":"assistant","content":[{"type":"tool_use","id":"call_1","name":"Read","input":{}}]},
					{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1",%s}]}
				]}`, tt.fields))
				output, errTranslate := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5", input, stream)
				if errTranslate != nil {
					t.Fatal(errTranslate)
				}
				if !ojson.ValidBytes(output) {
					t.Fatalf("invalid translated JSON: %s", output)
				}
				response := ojson.GetBytesNoCopy(output, "request.contents.1.parts.0.functionResponse")
				if response.Get("id").String() != "call_1" || response.Get("name").String() != "Read" {
					t.Fatalf("tool result lost its call identity: %s", response.Raw)
				}
				if got := response.Get("response").Raw; got != tt.wantResponse {
					t.Fatalf("functionResponse.response = %s, want %s", got, tt.wantResponse)
				}
				if tt.wantImage {
					if got := response.Get("parts.0.inlineData").Raw; got != `{"mimeType":"image/png","data":"aGVsbG8="}` {
						t.Fatalf("functionResponse.parts[0].inlineData = %s", got)
					}
				} else if response.Get("parts").Exists() {
					t.Fatalf("unexpected functionResponse.parts: %s", response.Get("parts").Raw)
				}
			})
		}
	}
}

func TestConvertClaudeRequestToAntigravity_ToolResultDocumentExtractedToParts(t *testing.T) {
	tests := []struct {
		name       string
		content    string
		wantResult string
	}{
		{
			name:       "array text and pdf document",
			content:    `[{"type":"text","text":"Loaded sample.pdf"},{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0xLjQK"}}]`,
			wantResult: `{"text":"Loaded sample.pdf","type":"text"}`,
		},
		{
			name:       "array pdf document only",
			content:    `[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0xLjQK"}}]`,
			wantResult: `""`,
		},
		{
			name:       "object pdf document",
			content:    `{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0xLjQK"}}`,
			wantResult: `""`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := []byte(fmt.Sprintf(`{
				"model": "claude-sonnet-4-6",
				"messages": [
					{"role": "assistant", "content": [{"type": "tool_use", "id": "call_pdf", "name": "read_file", "input": {}}]},
					{"role": "user", "content": [{"type": "tool_result", "tool_use_id": "call_pdf", "content": %s}]}
				]
			}`, tt.content))

			output, err := ConvertClaudeRequestToAntigravity("claude-sonnet-4-6", input, false)
			if err != nil {
				t.Fatalf("ConvertClaudeRequestToAntigravity failed: %v", err)
			}
			fr := ojson.GetBytesNoCopy(output, "request.contents.1.parts.0.functionResponse")
			if !fr.Exists() {
				t.Fatalf("functionResponse missing: %s", output)
			}
			if got := fr.Get("parts.0.inlineData").Raw; got != `{"mimeType":"application/pdf","data":"JVBERi0xLjQK"}` {
				t.Fatalf("functionResponse.parts[0].inlineData = %s, want pdf inlineData; fr=%s", got, fr.Raw)
			}
			if strings.Contains(fr.Get("response.result").Raw, "JVBERi0xLjQK") {
				t.Fatalf("base64 PDF leaked into response.result: %s", fr.Get("response.result").Raw)
			}
			if tt.wantResult == `""` {
				if fr.Get("response.result").String() != "" {
					t.Fatalf("response.result = %s, want empty string", fr.Get("response.result").Raw)
				}
			} else if got := fr.Get("response.result.text").String(); got != "Loaded sample.pdf" {
				t.Fatalf("response.result.text = %q, want Loaded sample.pdf (raw=%s)", got, fr.Get("response.result").Raw)
			}
		})
	}
}

func TestConvertClaudeRequestToAntigravity_SanitizesGenerationConstraints(t *testing.T) {
	t.Run("preserves native numeric max_tokens and filters mixed stop_sequences", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			maxTokens  string
			wantRawMax string
		}{
			{name: "zero max_tokens preserved", maxTokens: "0", wantRawMax: "0"},
			{name: "fractional max_tokens passed verbatim", maxTokens: "1024.9", wantRawMax: "1024.9"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				inputJSON := []byte(`{
					"model": "gemini-3.8-flash",
					"max_tokens": ` + tc.maxTokens + `,
					"stop_sequences": ["STOP", "\n", " ", "", 42, null],
					"messages": [{"role": "user", "content": "hi"}]
				}`)
				output, errConvert := ConvertClaudeRequestToAntigravity("gemini-3.8-flash", inputJSON, false)
				if errConvert != nil {
					t.Fatalf("ConvertClaudeRequestToAntigravity() error = %v", errConvert)
				}
				genConfig := ojson.GetBytesNoCopy(output, "request.generationConfig")
				if got := genConfig.Get("maxOutputTokens").Raw; got != tc.wantRawMax {
					t.Fatalf("maxOutputTokens raw = %q, want %s; output=%s", got, tc.wantRawMax, output)
				}
				stops := genConfig.Get("stopSequences").Array()
				wantStops := []string{"STOP", "\n", " "}
				if len(stops) != len(wantStops) {
					t.Fatalf("stopSequences = %s, want %v", genConfig.Get("stopSequences").Raw, wantStops)
				}
				for i, want := range wantStops {
					if got := stops[i].String(); got != want {
						t.Fatalf("stopSequences[%d] = %q, want %q", i, got, want)
					}
				}
			})
		}
	})

	t.Run("omits non-numeric max_tokens, empty stop_sequences, and invalid output_config.format", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			payload string
		}{
			{
				name:    "null max_tokens and empty stop_sequences",
				payload: `{"model":"claude-sonnet-5-5-high","max_tokens":null,"stop_sequences":["",false],"output_config":{"effort":"high"},"messages":[{"role":"user","content":"hi"}]}`,
			},
			{
				name:    "string max_tokens and json_schema without schema object",
				payload: `{"model":"claude-sonnet-5-5-high","max_tokens":"256","stop_sequences":[],"output_config":{"format":{"type":"json_schema"}},"messages":[{"role":"user","content":"hi"}]}`,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				output, errConvert := ConvertClaudeRequestToAntigravity("claude-sonnet-5-5-high", []byte(tc.payload), false)
				if errConvert != nil {
					t.Fatalf("ConvertClaudeRequestToAntigravity() error = %v", errConvert)
				}
				genConfig := ojson.GetBytesNoCopy(output, "request.generationConfig")
				for _, key := range []string{"maxOutputTokens", "stopSequences", "responseMimeType", "responseSchema", "responseJsonSchema"} {
					if genConfig.Get(key).Exists() {
						t.Fatalf("request.generationConfig.%s should be omitted, got %s; output=%s", key, genConfig.Get(key).Raw, output)
					}
				}
			})
		}
	})
}

func TestConvertClaudeRequestToAntigravity_SkipsEmptyPartsAndMalformedInlineData(t *testing.T) {
	t.Run("skips empty string message content without emitting empty part objects", func(t *testing.T) {
		inputJSON := []byte(`{
			"model": "claude-sonnet-4-6",
			"messages": [
				{"role": "user", "content": ""},
				{"role": "assistant", "content": ""},
				{"role": "user", "content": "hello"}
			]
		}`)

		output, errConvert := ConvertClaudeRequestToAntigravity("claude-sonnet-4-6", inputJSON, false)
		if errConvert != nil {
			t.Fatalf("ConvertClaudeRequestToAntigravity() error = %v", errConvert)
		}

		contents := ojson.GetBytesNoCopy(output, "request.contents").Array()
		if len(contents) != 1 {
			t.Fatalf("expected 1 non-empty content turn, got %d: %s", len(contents), ojson.GetBytesNoCopy(output, "request.contents").Raw)
		}
		parts := contents[0].Get("parts").Array()
		if len(parts) != 1 || parts[0].Get("text").String() != "hello" {
			t.Fatalf("unexpected parts = %s", contents[0].Get("parts").Raw)
		}
	})

	t.Run("skips empty array-form system text blocks", func(t *testing.T) {
		inputJSON := []byte(`{
			"model": "claude-sonnet-4-6",
			"system": [
				{"type": "text", "text": ""},
				{"type": "text", "text": "Keep this system prompt"}
			],
			"messages": [
				{"role": "user", "content": "hello"}
			]
		}`)

		output, errConvert := ConvertClaudeRequestToAntigravity("claude-sonnet-4-6", inputJSON, false)
		if errConvert != nil {
			t.Fatalf("ConvertClaudeRequestToAntigravity() error = %v", errConvert)
		}

		parts := ojson.GetBytesNoCopy(output, "request.systemInstruction.parts").Array()
		if len(parts) != 1 || parts[0].Get("text").String() != "Keep this system prompt" {
			t.Fatalf("unexpected systemInstruction.parts = %s", ojson.GetBytesNoCopy(output, "request.systemInstruction.parts").Raw)
		}

		emptyOnlyInput := []byte(`{
			"model": "claude-sonnet-4-6",
			"system": [
				{"type": "text", "text": ""}
			],
			"messages": [
				{"role": "user", "content": "hello"}
			]
		}`)
		emptyOnlyOutput, errEmptyOnly := ConvertClaudeRequestToAntigravity("claude-sonnet-4-6", emptyOnlyInput, false)
		if errEmptyOnly != nil {
			t.Fatalf("ConvertClaudeRequestToAntigravity() error = %v", errEmptyOnly)
		}
		if ojson.GetBytesNoCopy(emptyOnlyOutput, "request.systemInstruction").Exists() {
			t.Fatalf("expected request.systemInstruction to be omitted, got %s", ojson.GetBytesNoCopy(emptyOnlyOutput, "request.systemInstruction").Raw)
		}
	})

	t.Run("omits empty attachments and rejects unlabelled tool-result bytes", func(t *testing.T) {
		cases := []struct {
			name        string
			content     string
			missingMIME bool
		}{
			{name: "array empty source", content: `[{"type":"image","source":{"type":"base64"}}]`},
			{name: "object empty source", content: `{"type":"image","source":{"type":"base64"}}`},
			{name: "object missing data", content: `{"type":"image","source":{"type":"base64","media_type":"image/png"}}`},
			{name: "object missing media_type", content: `{"type":"image","source":{"type":"base64","data":"AAAA"}}`, missingMIME: true},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				inputJSON := []byte(fmt.Sprintf(`{
					"model": "claude-sonnet-4-6",
					"messages": [
						{"role": "assistant", "content": [{"type": "tool_use", "id": "call_1", "name": "read_img", "input": {}}]},
						{"role": "user", "content": [{"type": "tool_result", "tool_use_id": "call_1", "content": %s}]}
					]
				}`, tc.content))

				output, errConvert := ConvertClaudeRequestToAntigravity("claude-sonnet-4-6", inputJSON, false)
				if tc.missingMIME {
					assertAntigravityClaudeMissingMIME(t, output, errConvert)
					return
				}
				if errConvert != nil {
					t.Fatalf("ConvertClaudeRequestToAntigravity() error = %v", errConvert)
				}
				fr := ojson.GetBytesNoCopy(output, "request.contents.1.parts.0.functionResponse")
				if !fr.Exists() {
					t.Fatalf("functionResponse missing: %s", output)
				}
				if fr.Get("parts").Exists() {
					t.Fatalf("expected malformed base64 image not to emit functionResponse.parts, got %s", fr.Get("parts").Raw)
				}
				if strings.Contains(fr.Get("response").Raw, "AAAA") {
					t.Fatalf("expected malformed base64 image data not to leak into response, got %s", fr.Get("response").Raw)
				}
			})
		}
	})

	t.Run("omits empty images and rejects unlabelled bytes in message turns", func(t *testing.T) {
		incompleteSources := []struct {
			name        string
			source      string
			missingMIME bool
		}{
			{name: "empty base64 source", source: `{"type":"base64"}`},
			{name: "missing data", source: `{"type":"base64","media_type":"image/png"}`},
			{name: "missing media_type", source: `{"type":"base64","data":"AAAA"}`, missingMIME: true},
		}

		for _, tc := range incompleteSources {
			t.Run(tc.name+" alone in user turn", func(t *testing.T) {
				inputJSON := []byte(fmt.Sprintf(`{
					"model": "claude-sonnet-4-6",
					"messages": [
						{"role": "user", "content": [{"type": "image", "source": %s}]}
					]
				}`, tc.source))

				output, errConvert := ConvertClaudeRequestToAntigravity("claude-sonnet-4-6", inputJSON, false)
				if tc.missingMIME {
					assertAntigravityClaudeMissingMIME(t, output, errConvert)
					return
				}
				var unsupported *translatorcommon.UnsupportedPartError
				if !errors.As(errConvert, &unsupported) || unsupported.Type != "image" || unsupported.StatusCode() != 400 {
					t.Fatalf("err = %v, want unsupported content part: image (400); output = %s", errConvert, output)
				}
				if strings.Contains(string(output), "inlineData") {
					t.Fatalf("expected no inlineData in output, got %s", output)
				}
			})

			t.Run(tc.name+" beside text in user turn", func(t *testing.T) {
				inputJSON := []byte(fmt.Sprintf(`{
					"model": "claude-sonnet-4-6",
					"messages": [
						{"role": "user", "content": [{"type": "text", "text": "keep me"}, {"type": "image", "source": %s}]}
					]
				}`, tc.source))

				output, errConvert := ConvertClaudeRequestToAntigravity("claude-sonnet-4-6", inputJSON, false)
				if tc.missingMIME {
					assertAntigravityClaudeMissingMIME(t, output, errConvert)
					return
				}
				if errConvert != nil {
					t.Fatalf("ConvertClaudeRequestToAntigravity() error = %v", errConvert)
				}
				parts := ojson.GetBytesNoCopy(output, "request.contents.0.parts").Array()
				if len(parts) != 1 || parts[0].Get("text").String() != "keep me" {
					t.Fatalf("expected only text part to remain, got %s", ojson.GetBytesNoCopy(output, "request.contents.0.parts").Raw)
				}
			})

			t.Run(tc.name+" in assistant turn", func(t *testing.T) {
				inputJSON := []byte(fmt.Sprintf(`{
					"model": "claude-sonnet-4-6",
					"messages": [
						{"role": "user", "content": "hi"},
						{"role": "assistant", "content": [{"type": "text", "text": "reply"}, {"type": "image", "source": %s}]}
					]
				}`, tc.source))

				output, errConvert := ConvertClaudeRequestToAntigravity("claude-sonnet-4-6", inputJSON, false)
				if tc.missingMIME {
					assertAntigravityClaudeMissingMIME(t, output, errConvert)
					return
				}
				if errConvert != nil {
					t.Fatalf("ConvertClaudeRequestToAntigravity() error = %v", errConvert)
				}
				parts := ojson.GetBytesNoCopy(output, "request.contents.1.parts").Array()
				if len(parts) != 1 || parts[0].Get("text").String() != "reply" {
					t.Fatalf("expected only assistant text part to remain, got %s", ojson.GetBytesNoCopy(output, "request.contents.1.parts").Raw)
				}
			})
		}
	})
}

func TestConvertClaudeRequestToAntigravity_AlignsSplitOutOfOrderParallelToolResults(t *testing.T) {
	inputJSON := []byte(`{
		"model": "gemini-4-neon",
		"messages": [
			{"role": "user", "content": "Run bash and read"},
			{"role": "assistant", "content": [
				{"type": "tool_use", "id": "call_bash_19", "name": "Bash", "input": {"cmd": "pwd"}},
				{"type": "tool_use", "id": "call_read_20", "name": "Read", "input": {"file_path": "main.go"}}
			]},
			{"role": "user", "content": [
				{"type": "tool_result", "tool_use_id": "call_read_20", "content": "package main"}
			]},
			{"role": "user", "content": [
				{"type": "tool_result", "tool_use_id": "call_bash_19", "content": "/workspace"}
			]}
		]
	}`)

	for _, model := range []string{"gemini-4-neon", "claude-sonnet-4-6"} {
		t.Run(model, func(t *testing.T) {
			output, err := ConvertClaudeRequestToAntigravity(model, inputJSON, false)
			if err != nil {
				t.Fatalf("ConvertClaudeRequestToAntigravity(%s) error = %v", model, err)
			}
			respParts := ojson.GetBytesNoCopy(output, "request.contents.2.parts").Array()
			if len(respParts) != 2 {
				t.Fatalf("response parts length = %d, want 2; output=%s", len(respParts), output)
			}
			if got := respParts[0].Get("functionResponse.id").String(); got != "call_bash_19" {
				t.Fatalf("parts[0].functionResponse.id = %q, want call_bash_19; output=%s", got, output)
			}
			if got := respParts[1].Get("functionResponse.id").String(); got != "call_read_20" {
				t.Fatalf("parts[1].functionResponse.id = %q, want call_read_20; output=%s", got, output)
			}
			if errPairing := internalsignature.ValidateGeminiFunctionCallPairing(output); errPairing != nil {
				t.Fatalf("ValidateGeminiFunctionCallPairing failed: %v; output=%s", errPairing, output)
			}
		})
	}
}

func TestConvertClaudeRequestToAntigravity_AnthropicAliasesInterleavedHintAndTurnSplit(t *testing.T) {
	inputJSON := []byte(`{
		"thinking": {"type": "adaptive"},
		"tools": [
			{
				"name": "lookup",
				"description": "Lookup info",
				"input_schema": {"type": "object", "properties": {"q": {"type": "string"}}}
			}
		],
		"messages": [
			{"role": "user", "content": [{"type": "text", "text": "find x"}]},
			{
				"role": "assistant",
				"content": [
					{"type": "tool_use", "id": "toolu_1", "name": "lookup", "input": {"q": "x"}}
				]
			},
			{
				"role": "user",
				"content": [
					{"type": "tool_result", "tool_use_id": "toolu_1", "content": "result_x"},
					{"type": "text", "text": "now summarize"}
				]
			}
		]
	}`)

	models := []string{
		"claude-opus-4-6-thinking",
		"fable-5-thinking",
		"opus-4-6-thinking",
		"sonnet-4-6-thinking",
		"haiku-4-5-thinking",
		"anthropic/custom-thinking",
		"anthropic/custom-gpt-thinking",
	}
	for _, model := range models {
		t.Run(model, func(t *testing.T) {
			out, errConvert := ConvertClaudeRequestToAntigravity(model, inputJSON, true)
			if errConvert != nil {
				t.Fatalf("ConvertClaudeRequestToAntigravity(%q) error = %v", model, errConvert)
			}
			sysText := ojson.GetBytesNoCopy(out, "request.systemInstruction.parts.0.text").String()
			if !strings.Contains(sysText, "Interleaved thinking is enabled.") {
				t.Fatalf("model %q: expected interleavedHint in systemInstruction, got: %s", model, ojson.GetBytesNoCopy(out, "request.systemInstruction").Raw)
			}
			contents := ojson.GetBytesNoCopy(out, "request.contents").Array()
			if len(contents) != 4 {
				t.Fatalf("model %q: expected split user turns (4 contents), got %d: %s", model, len(contents), string(out))
			}
			if !contents[2].Get("parts.0.functionResponse").Exists() || contents[3].Get("parts.0.text").String() != "now summarize" {
				t.Fatalf("model %q: expected contents[2]=functionResponse and contents[3]=text, got: %s", model, string(out))
			}
		})
	}

	t.Run("fable-5_non_thinking_splits_turns_without_interleaved_hint", func(t *testing.T) {
		out, errConvert := ConvertClaudeRequestToAntigravity("fable-5", inputJSON, true)
		if errConvert != nil {
			t.Fatalf("ConvertClaudeRequestToAntigravity(fable-5) error = %v", errConvert)
		}
		if sysText := ojson.GetBytesNoCopy(out, "request.systemInstruction.parts.0.text").String(); strings.Contains(sysText, "Interleaved thinking is enabled.") {
			t.Fatalf("expected non-thinking fable-5 not to inject interleavedHint, got: %s", sysText)
		}
		contents := ojson.GetBytesNoCopy(out, "request.contents").Array()
		if len(contents) != 4 {
			t.Fatalf("expected fable-5 to split user turns (4 contents), got %d: %s", len(contents), string(out))
		}
	})

	t.Run("provider:opus-4-6_matches_executor_non_anthropic_branch", func(t *testing.T) {
		out, errConvert := ConvertClaudeRequestToAntigravity("provider:opus-4-6-thinking", inputJSON, true)
		if errConvert != nil {
			t.Fatalf("ConvertClaudeRequestToAntigravity(provider:opus-4-6-thinking) error = %v", errConvert)
		}
		if sysText := ojson.GetBytesNoCopy(out, "request.systemInstruction.parts.0.text").String(); strings.Contains(sysText, "Interleaved thinking is enabled.") {
			t.Fatalf("expected provider:opus-4-6-thinking not to inject interleavedHint, got: %s", sysText)
		}
		contents := ojson.GetBytesNoCopy(out, "request.contents").Array()
		if len(contents) != 3 {
			t.Fatalf("expected provider:opus-4-6-thinking to follow non-Claude branch (3 contents), got %d: %s", len(contents), string(out))
		}
	})
}
