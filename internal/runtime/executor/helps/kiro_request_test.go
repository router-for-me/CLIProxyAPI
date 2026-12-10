package helps

import (
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func buildKiroTest(t *testing.T, claude string, opts KiroRequestOptions) ojson.Result {
	t.Helper()
	if opts.ModelID == "" {
		opts.ModelID = "claude-sonnet-5"
	}
	if opts.ConversationID == "" {
		opts.ConversationID = "conv-1"
	}
	out, err := BuildKiroPayload([]byte(claude), opts)
	if err != nil {
		t.Fatal(err)
	}
	if !ojson.ValidBytes(out) {
		t.Fatalf("invalid JSON: %s", out)
	}
	return ojson.ParseBytes(out)
}

func assertKiroString(t *testing.T, root ojson.Result, path, want string) {
	t.Helper()
	if got := root.Get(path).String(); got != want {
		t.Fatalf("%s = %q, want %q\npayload: %s", path, got, want, root.Raw)
	}
}

func TestBuildKiroPayloadTextAndSystem(t *testing.T) {
	root := buildKiroTest(t, `{
		"model":"claude-sonnet-5",
		"system":[{"type":"text","text":"Be terse."},{"type":"text","text":"Use English."}],
		"messages":[
			{"role":"user","content":"Hi"},
			{"role":"assistant","content":[{"type":"text","text":"Hello!"}]},
			{"role":"user","content":[{"type":"text","text":"What is 2+2?"}]}
		]}`, KiroRequestOptions{ProfileArn: "arn:aws:codewhisperer:us-east-1:1:profile/P"})

	assertKiroString(t, root, "profileArn", "arn:aws:codewhisperer:us-east-1:1:profile/P")
	assertKiroString(t, root, "agentMode", "vibe")
	assertKiroString(t, root, "conversationState.conversationId", "conv-1")
	assertKiroString(t, root, "conversationState.chatTriggerType", "MANUAL")
	assertKiroString(t, root, "conversationState.history.0.userInputMessage.content", "Be terse.\nUse English.")
	assertKiroString(t, root, "conversationState.history.1.assistantResponseMessage.content", "I will follow these instructions.")
	assertKiroString(t, root, "conversationState.history.2.userInputMessage.content", "Hi")
	assertKiroString(t, root, "conversationState.history.2.userInputMessage.modelId", "claude-sonnet-5")
	assertKiroString(t, root, "conversationState.history.2.userInputMessage.origin", "AI_EDITOR")
	assertKiroString(t, root, "conversationState.history.3.assistantResponseMessage.content", "Hello!")
	assertKiroString(t, root, "conversationState.currentMessage.userInputMessage.content", "What is 2+2?")
	if n := len(root.Get("conversationState.history").Array()); n != 4 {
		t.Fatalf("history length = %d", n)
	}
	if root.Get("additionalModelRequestFields").Exists() {
		t.Fatalf("unexpected additionalModelRequestFields: %s", root.Get("additionalModelRequestFields").Raw)
	}
}

func TestBuildKiroPayloadToolsAndResults(t *testing.T) {
	root := buildKiroTest(t, `{
		"tools":[
			{"name":"read_file","description":"Read a file","input_schema":{"$schema":"x","title":"T","type":"object","properties":{"path":{"type":"string"}},"required":["path"]}},
			{"name":"bare","input_schema":{"required":"oops"}},
			{"type":"web_search_20250305","name":"web_search"}
		],
		"messages":[
			{"role":"user","content":"Read a.txt and b.txt"},
			{"role":"assistant","content":[
				{"type":"text","text":"Reading."},
				{"type":"tool_use","id":"t1","name":"read_file","input":{"path":"a.txt"}},
				{"type":"tool_use","id":"t2","name":"read_file","input":{"path":"b.txt"}},
				{"type":"tool_use","id":"t1","name":"read_file","input":{"path":"a.txt"}}
			]},
			{"role":"user","content":[
				{"type":"tool_result","tool_use_id":"t1","content":"AAA"},
				{"type":"tool_result","tool_use_id":"stale","content":"orphan"}
			]},
			{"role":"user","content":[
				{"type":"tool_result","tool_use_id":"t2","is_error":true,"content":[{"type":"text","text":"denied"},{"type":"image","source":{}}]},
				{"type":"text","text":"[Request interrupted]"}
			]}
		]}`, KiroRequestOptions{})

	history := root.Get("conversationState.history").Array()
	if len(history) != 2 {
		t.Fatalf("history = %s", root.Get("conversationState.history").Raw)
	}
	uses := root.Get("conversationState.history.1.assistantResponseMessage.toolUses").Array()
	if len(uses) != 2 || uses[0].Get("toolUseId").String() != "t1" || uses[1].Get("input.path").String() != "b.txt" {
		t.Fatalf("toolUses = %s", root.Get("conversationState.history.1.assistantResponseMessage.toolUses").Raw)
	}

	current := root.Get("conversationState.currentMessage.userInputMessage")
	assertKiroString(t, current, "content", "[Request interrupted]")
	results := current.Get("userInputMessageContext.toolResults").Array()
	if len(results) != 2 {
		t.Fatalf("toolResults = %s", current.Get("userInputMessageContext.toolResults").Raw)
	}
	assertKiroString(t, results[0], "toolUseId", "t1")
	assertKiroString(t, results[0], "content.0.text", "AAA")
	assertKiroString(t, results[0], "status", "success")
	assertKiroString(t, results[1], "toolUseId", "t2")
	assertKiroString(t, results[1], "status", "error")
	assertKiroString(t, results[1], "content.0.text", "denied")

	tools := current.Get("userInputMessageContext.tools").Array()
	if len(tools) != 2 {
		t.Fatalf("tools = %s", current.Get("userInputMessageContext.tools").Raw)
	}
	schema := tools[0].Get("toolSpecification.inputSchema.json")
	if schema.Get("title").Exists() || schema.Get(`\$schema`).Exists() || schema.Get("required.0").String() != "path" {
		t.Fatalf("schema not normalized: %s", schema.Raw)
	}
	bare := tools[1].Get("toolSpecification")
	assertKiroString(t, bare, "description", "bare")
	if bare.Get("inputSchema.json.required").Exists() || bare.Get("inputSchema.json.type").String() != "object" || !bare.Get("inputSchema.json.properties").IsObject() {
		t.Fatalf("bare schema = %s", bare.Get("inputSchema.json").Raw)
	}
}

func TestBuildKiroPayloadSynthesizesMissingToolResultsAndPlaceholderTools(t *testing.T) {
	root := buildKiroTest(t, `{"messages":[
		{"role":"user","content":"go"},
		{"role":"assistant","content":[{"type":"tool_use","id":"t9","name":"bash","input":{"cmd":"ls"}}]}
	]}`, KiroRequestOptions{})
	current := root.Get("conversationState.currentMessage.userInputMessage")
	assertKiroString(t, current, "userInputMessageContext.toolResults.0.toolUseId", "t9")
	assertKiroString(t, current, "userInputMessageContext.toolResults.0.status", "error")
	assertKiroString(t, current, "userInputMessageContext.tools.0.toolSpecification.name", "bash")
}

func TestBuildKiroPayloadImages(t *testing.T) {
	root := buildKiroTest(t, `{"messages":[{"role":"user","content":[
		{"type":"text","text":"What is this?"},
		{"type":"image","source":{"type":"base64","media_type":"image/png","data":"aGVsbG8="}},
		{"type":"image","source":{"type":"url","url":"data:image/jpeg;base64,aGk"}}
	]}]}`, KiroRequestOptions{})
	images := root.Get("conversationState.currentMessage.userInputMessage.images").Array()
	if len(images) != 2 {
		t.Fatalf("images = %s", root.Raw)
	}
	assertKiroString(t, images[0], "format", "png")
	assertKiroString(t, images[0], "source.bytes", "aGVsbG8=")
	assertKiroString(t, images[1], "format", "jpeg")
	assertKiroString(t, images[1], "source.bytes", "aGk=")

	for _, bad := range []string{
		`{"type":"image","source":{"type":"base64","media_type":"image/bmp","data":"aGk="}}`,
		`{"type":"image","source":{"type":"url","url":"https://example.com/a.png"}}`,
		`{"type":"image","source":{"type":"base64","media_type":"image/png","data":"!!!"}}`,
	} {
		_, err := BuildKiroPayload([]byte(`{"messages":[{"role":"user","content":[`+bad+`]}]}`), KiroRequestOptions{ModelID: "m"})
		if _, ok := err.(*KiroRequestError); !ok {
			t.Fatalf("image %s: err = %v, want KiroRequestError", bad, err)
		}
	}
}

func TestBuildKiroPayloadReasoningReplay(t *testing.T) {
	claude := `{"messages":[
		{"role":"user","content":"a"},
		{"role":"assistant","content":[{"type":"thinking","thinking":"hmm","signature":"sig"},{"type":"text","text":"b"}]},
		{"role":"user","content":"c"},
		{"role":"assistant","content":[{"type":"thinking","thinking":"unsigned"},{"type":"text","text":"d"}]},
		{"role":"user","content":"e"}
	]}`
	root := buildKiroTest(t, claude, KiroRequestOptions{})
	assertKiroString(t, root, "conversationState.history.1.assistantResponseMessage.reasoningContent.reasoningText.text", "hmm")
	assertKiroString(t, root, "conversationState.history.1.assistantResponseMessage.reasoningContent.reasoningText.signature", "sig")
	if root.Get("conversationState.history.3.assistantResponseMessage.reasoningContent").Exists() {
		t.Fatal("unsigned thinking must not be replayed")
	}
	stripped := buildKiroTest(t, claude, KiroRequestOptions{StripReasoning: true})
	if stripped.Get("conversationState.history.1.assistantResponseMessage.reasoningContent").Exists() {
		t.Fatal("StripReasoning kept reasoningContent")
	}
}

func TestKiroModelRequestFields(t *testing.T) {
	cases := []struct {
		name, model, claude, want string
	}{
		{"claude adaptive effort", "claude-opus-5", `{"thinking":{"type":"adaptive"},"output_config":{"effort":"max"}}`, `{"output_config":{"effort":"max"},"thinking":{"type":"adaptive"}}`},
		{"claude budget to effort", "claude-sonnet-5", `{"thinking":{"type":"enabled","budget_tokens":12000,"display":"omitted"}}`, `{"output_config":{"effort":"high"},"thinking":{"display":"omitted","type":"adaptive"}}`},
		{"claude unsupported effort falls back", "claude-sonnet-5", `{"output_config":{"effort":"xhigh"}}`, `{"output_config":{"effort":"high"}}`},
		{"claude disabled", "claude-sonnet-5", `{"thinking":{"type":"disabled"},"output_config":{"effort":"low"}}`, `{"thinking":{"type":"disabled"}}`},
		{"haiku has no effort", "claude-haiku-4.5", `{"thinking":{"type":"enabled","budget_tokens":4000}}`, `{"thinking":{"type":"adaptive"}}`},
		{"gpt reasoning", "gpt-5.6-sol", `{"thinking":{"type":"adaptive"},"output_config":{"effort":"xhigh"}}`, `{"reasoning":{"effort":"xhigh"}}`},
		{"gpt disabled", "gpt-5.6-sol", `{"thinking":{"type":"disabled"}}`, `{"reasoning":{"effort":"none"}}`},
		{"auto sends nothing", "auto", `{"thinking":{"type":"adaptive"},"output_config":{"effort":"high"}}`, ``},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := buildKiroTest(t, `{"messages":[{"role":"user","content":"x"}],`+tc.claude[1:], KiroRequestOptions{ModelID: tc.model})
			if got := root.Get("additionalModelRequestFields").Raw; got != tc.want {
				t.Fatalf("additionalModelRequestFields = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestBuildKiroPayloadFailsToolUseInterruptedByTextTurn(t *testing.T) {
	root := buildKiroTest(t, `{"messages":[
		{"role":"user","content":"go"},
		{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"bash","input":{"cmd":"ls"}}]},
		{"role":"user","content":"stop, do something else"},
		{"role":"assistant","content":"ok"},
		{"role":"user","content":"thanks"}
	]}`, KiroRequestOptions{})
	interrupted := root.Get("conversationState.history.2.userInputMessage")
	assertKiroString(t, interrupted, "userInputMessageContext.toolResults.0.toolUseId", "t1")
	assertKiroString(t, interrupted, "userInputMessageContext.toolResults.0.status", "error")
}

func TestBuildKiroPayloadKeepsClientFunctionNamedWebSearch(t *testing.T) {
	root := buildKiroTest(t, `{
		"tools":[{"name":"web_search","description":"Search","input_schema":{"type":"object","properties":{"q":{"type":"string"}}}}],
		"messages":[{"role":"user","content":"find it"}]
	}`, KiroRequestOptions{})
	if !strings.Contains(root.Raw, `"web_search"`) {
		t.Fatalf("client function web_search was dropped: %s", root.Raw)
	}
}

func TestBuildKiroPayloadToolChoiceNoneDeclaresNoTools(t *testing.T) {
	root := buildKiroTest(t, `{
		"tool_choice":{"type":"none"},
		"tools":[{"name":"read_file","input_schema":{"type":"object"}}],
		"messages":[{"role":"user","content":"just talk"}]
	}`, KiroRequestOptions{})
	if strings.Contains(root.Raw, `"read_file"`) {
		t.Fatalf("tool_choice none still declared tools: %s", root.Raw)
	}
}
