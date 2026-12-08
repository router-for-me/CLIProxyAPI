package claude

import (
	"errors"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	translatorcommon "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
)

func TestAntigravityClaudeCurrentThinkingDoesNotTrustUnsignedHistory(t *testing.T) {
	const model = "claude-sonnet-4-5-thinking"
	const prefix = `{"messages":[{"role":"user","content":"first"},{"role":"assistant","content":[{"type":"thinking","thinking":"unsigned historical thought"},{"type":"text","text":"visible history"}]},{"role":"user","content":"next"}],"system":"original prompt","tools":[{"name":"ping","input_schema":{"type":"object"}}],"thinking":`
	for _, tc := range []struct {
		name, settings, path string
		want                 string
		hint                 bool
	}{
		{"budget", `{"type":"enabled","budget_tokens":2048}`, "thinkingBudget", "2048", true},
		{"adaptive", `{"type":"adaptive"}`, "thinkingLevel", "high", true},
		{"disabled", `{"type":"disabled"}`, "thinkingBudget", "", false},
		{"missing budget", `{"type":"enabled"}`, "thinkingBudget", "", false},
		{"zero budget", `{"type":"enabled","budget_tokens":0}`, "thinkingBudget", "0", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, err := ConvertClaudeRequestToAntigravity(model, []byte(prefix+tc.settings+"}"), false)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(body), "unsigned historical thought") || !strings.Contains(string(body), "visible history") {
				t.Fatalf("unsigned history was forwarded or visible history was lost: %s", body)
			}
			if got := ojson.GetBytesNoCopy(body, "request.generationConfig.thinkingConfig."+tc.path).String(); got != tc.want {
				t.Fatalf("current thinking config = %q, want %q: %s", got, tc.want, body)
			}
			prompt := ojson.GetBytesNoCopy(body, "request.systemInstruction.parts.0.text").String()
			if !strings.HasPrefix(prompt, "original prompt") || strings.Contains(prompt, "Interleaved thinking is enabled") != tc.hint {
				t.Fatalf("thinking hint disagrees with the current request: %s", body)
			}
		})
	}
}

func TestAntigravityClaudeDeclaresParameterlessTools(t *testing.T) {
	for _, schema := range []string{"", `,"input_schema":null`} {
		body, err := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5", []byte(`{"messages":[{"role":"user","content":"ping"}],"tools":[{"name":"mcp/ping"`+schema+`}],"tool_choice":{"type":"tool","name":"mcp/ping"}}`), false)
		if err != nil {
			t.Fatal(err)
		}
		tool := ojson.GetBytesNoCopy(body, "request.tools.0.functionDeclarations.0")
		allowed := ojson.GetBytesNoCopy(body, "request.toolConfig.functionCallingConfig.allowedFunctionNames.0").String()
		if allowed != "mcp_ping" || tool.Get("name").String() != allowed || tool.Get("parametersJsonSchema").Raw != `{"type":"object","properties":{}}` {
			t.Fatalf("parameterless tool was not declared for the forced selection: %s", body)
		}
	}
}

func TestAntigravityClaudeRejectsOctetStreamInToolResult(t *testing.T) {
	input := []byte(`{"messages":[{"role":"user","content":[{"type":"text","text":"hello"},{"type":"tool_result","tool_use_id":"tool-1","content":{"type":"document","source":{"type":"base64","data":"QUJD","media_type":"application/octet-stream"}}}]}]}`)
	_, err := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5", input, false)
	var unsupported *translatorcommon.UnsupportedPartError
	if !errors.As(err, &unsupported) || unsupported.StatusCode() != 400 || !unsupported.IsRequestScoped() {
		t.Fatalf("expected a request-scoped MIME error, got %v", err)
	}
}

func TestAntigravityClaudeWebSearchOrdersCitationsAndAccountsForCache(t *testing.T) {
	const input = `{"tools":[{"type":"web_search_20250305"}]}`
	const translated = `{"request":{"tools":[{"googleSearch":{}}]}}`
	const response = `{"response":{"usageMetadata":{"promptTokenCount":10,"cachedContentTokenCount":4,"totalTokenCount":17},"candidates":[{"finishReason":"STOP","content":{"parts":[{"text":"first and second"}]},"groundingMetadata":{"groundingChunks":[{"web":{"uri":"https://example.test/first"}},{"web":{"uri":"https://example.test/second"}}],"groundingSupports":[{"segment":{"startIndex":10,"endIndex":16},"groundingChunkIndices":[1]},{"segment":{"endIndex":5},"groundingChunkIndices":[0]}]}}]}}`
	body := ConvertAntigravityResponseToClaudeNonStream(t.Context(), "", []byte(input), []byte(translated), []byte(response), nil)
	usage := ojson.GetBytesNoCopy(body, "usage")
	if usage.Get("input_tokens").Int() != 6 || usage.Get("cache_read_input_tokens").Int() != 4 || usage.Get("output_tokens").Int() != 7 {
		t.Fatalf("incorrect prompt cache accounting: %s", body)
	}
	content := ojson.GetBytesNoCopy(body, "content")
	if content.Get("2.citations.0.cited_text").String() != "first" || content.Get("4.citations.0.cited_text").String() != "second" || content.Get("3.text").String() != " and " {
		t.Fatalf("unordered grounding input lost one of the citations: %s", body)
	}
	id := content.Get("0.id").String()
	if id == "" || id != content.Get("1.tool_use_id").String() || id == newClaudeWebSearchToolUseID() {
		t.Fatalf("tool-use ID is missing, inconsistent or reused: %s", body)
	}
}
