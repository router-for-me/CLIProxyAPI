package executor

import (
	"strconv"
	"strings"
	"testing"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// Anthropic answers 400 "This model does not support assistant message
// prefill" when a conversation for Fable, Opus/Sonnet 4.6+ or any 5.x model
// ends on an assistant turn, and 400 "final assistant content cannot end with
// trailing whitespace" for every model. Only the Responses translator handled
// the first case, so Chat Completions and native Messages clients failed.
func TestClaudeExecutor_TrailingAssistantReachesUpstreamValid(t *testing.T) {
	const chatPrefill = `{"model":"%s","max_tokens":64,"messages":[{"role":"user","content":"Say the word blue."},{"role":"assistant","content":"The word is   \n"}]}`
	const nativePrefill = `{"model":"%s","max_tokens":64,"messages":[{"role":"user","content":[{"type":"text","text":"Say the word blue."}]},{"role":"assistant","content":[{"type":"text","text":"The word is   \n"}]}]}`
	const nativePausedServerTool = `{"model":"%s","max_tokens":64,"messages":[{"role":"user","content":"Find news."},{"role":"assistant","content":[{"type":"server_tool_use","id":"srvtoolu_01","name":"web_search","input":{"query":"news"}}]}]}`
	const chatWhitespaceOnly = `{"model":"%s","max_tokens":64,"messages":[{"role":"user","content":"Say the word blue."},{"role":"assistant","content":" "}]}`
	const responsesPrefill = `{"model":"%s","max_output_tokens":64,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"Say the word blue."}]},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"The word is"}]}]}`
	const nativeUnansweredToolUse = `{"model":"%s","max_tokens":64,"messages":[{"role":"user","content":"Look it up."},{"role":"assistant","content":[{"type":"text","text":"Looking."},{"type":"tool_use","id":"toolu_01","name":"lookup","input":{}}]}]}`
	const nativeOnlyAssistant = `{"model":"%s","max_tokens":64,"messages":[{"role":"assistant","content":"Hello"}]}`

	for _, tc := range []struct {
		name, model, body string
		from              sdktranslator.Format
		wantMessages      int
		wantLastRole      string
		wantLastText      string
	}{
		{name: "chat completions prefill on opus 5.6 is answered with continue", model: "claude-opus-5-6", body: chatPrefill, from: sdktranslator.FormatOpenAI, wantMessages: 3, wantLastRole: "user", wantLastText: "Continue."},
		{name: "native prefill on opus 5.6 is answered with continue", model: "claude-opus-5-6", body: nativePrefill, from: sdktranslator.FormatClaude, wantMessages: 3, wantLastRole: "user", wantLastText: "Continue."},
		{name: "native prefill on opus 4.8 is answered with continue", model: "claude-opus-4-8", body: nativePrefill, from: sdktranslator.FormatClaude, wantMessages: 3, wantLastRole: "user", wantLastText: "Continue."},
		{name: "native prefill on opus 4.6 is answered with continue", model: "claude-opus-4-6", body: nativePrefill, from: sdktranslator.FormatClaude, wantMessages: 3, wantLastRole: "user", wantLastText: "Continue."},
		{name: "native prefill on fable is answered with continue", model: "claude-fable-5-2", body: nativePrefill, from: sdktranslator.FormatClaude, wantMessages: 3, wantLastRole: "user", wantLastText: "Continue."},
		{name: "native prefill on sonnet 4.6 is answered with continue", model: "claude-sonnet-4-6", body: nativePrefill, from: sdktranslator.FormatClaude, wantMessages: 3, wantLastRole: "user", wantLastText: "Continue."},
		{name: "native prefill on haiku 5.5 is answered with continue", model: "claude-haiku-5-5", body: nativePrefill, from: sdktranslator.FormatClaude, wantMessages: 3, wantLastRole: "user", wantLastText: "Continue."},
		{name: "chat prefill on haiku 4.5 keeps the prefill without trailing whitespace", model: "claude-haiku-4-5-20251001", body: chatPrefill, from: sdktranslator.FormatOpenAI, wantMessages: 2, wantLastRole: "assistant", wantLastText: "The word is"},
		{name: "native prefill on opus 4.5 keeps the prefill without trailing whitespace", model: "claude-opus-4-5-20251101", body: nativePrefill, from: sdktranslator.FormatClaude, wantMessages: 2, wantLastRole: "assistant", wantLastText: "The word is"},
		{name: "responses prefill on opus 4.8 is answered with continue", model: "claude-opus-4-8", body: responsesPrefill, from: sdktranslator.FormatOpenAIResponse, wantMessages: 3, wantLastRole: "user", wantLastText: "Continue."},
		{name: "unanswered tool call is left untouched", model: "claude-opus-5-6", body: nativeUnansweredToolUse, from: sdktranslator.FormatClaude, wantMessages: 2, wantLastRole: "assistant"},
		{name: "paused server tool turn is sent back", model: "claude-opus-5-6", body: nativePausedServerTool, from: sdktranslator.FormatClaude, wantMessages: 2, wantLastRole: "assistant"},
		{name: "whitespace-only prefill on opus 5.6 is dropped", model: "claude-opus-5-6", body: chatWhitespaceOnly, from: sdktranslator.FormatOpenAI, wantMessages: 1, wantLastRole: "user"},
		{name: "assistant-only conversation gets a user turn", model: "claude-opus-5-6", body: nativeOnlyAssistant, from: sdktranslator.FormatClaude, wantMessages: 2, wantLastRole: "user", wantLastText: "Continue."},
	} {
		for _, method := range []string{"Execute", "ExecuteStream", "CountTokens"} {
			t.Run(tc.name+"/"+method, func(t *testing.T) {
				payload := []byte(strings.Replace(tc.body, "%s", tc.model, 1))
				req := cliproxyexecutor.Request{Model: tc.model, Payload: payload}
				opts := cliproxyexecutor.Options{SourceFormat: tc.from}
				body, _ := captureClaudeIssue7000(t, NewClaudeExecutor(&config.Config{}), directClaudeAPIKeyAuth(), req, opts, method)

				messages := ojson.GetBytes(body, "messages").Array()
				if len(messages) != tc.wantMessages {
					t.Fatalf("upstream messages = %d, want %d: %s", len(messages), tc.wantMessages, ojson.GetBytes(body, "messages").Raw)
				}
				last := messages[len(messages)-1]
				if got := last.Get("role").String(); got != tc.wantLastRole {
					t.Fatalf("last role = %q, want %q: %s", got, tc.wantLastRole, last.Raw)
				}
				if tc.wantLastText == "Continue." && !strings.Contains(messages[len(messages)-2].Raw, "The word is") && tc.body != nativeOnlyAssistant {
					t.Fatalf("partial answer lost: %s", ojson.GetBytes(body, "messages").Raw)
				}
				if tc.wantLastText == "" {
					return
				}
				text := last.Get("content").String()
				if parts := last.Get("content"); parts.IsArray() {
					arr := parts.Array()
					text = arr[len(arr)-1].Get("text").String()
				}
				if text != tc.wantLastText {
					t.Fatalf("last assistant text = %q, want %q", text, tc.wantLastText)
				}
			})
		}
	}
}

// A dangling thinking block, a blank text block and an empty conversation are
// rejected as well, so none of them may survive in front of the user turn.
func TestClaudeExecutor_TrailingAssistantTailShapes(t *testing.T) {
	// Minimal native signature envelope; it names the model it was issued for.
	const signedModel = "claude-opus-5-6"
	channel := "\x08\x0c\x10\x02\x32" + string(rune(len(signedModel))) + signedModel
	container := "\x0a" + string(rune(len(channel))) + channel
	signature := base64.StdEncoding.EncodeToString([]byte("\x12" + string(rune(len(container))) + container + "\x18\x01"))
	thinking := `{"type":"thinking","thinking":"hidden","signature":"` + signature + `"}`
	const user = `{"role":"user","content":[{"type":"text","text":"Hi"}]}`
	const continueTurn = `{"role":"user","content":[{"type":"text","text":"Continue."}]}`
	assistant := func(blocks string) string { return `{"role":"assistant","content":[` + blocks + `]}` }

	for _, tc := range []struct {
		name, model, in, want string
	}{
		{"thinking-only tail is dropped", "claude-opus-5-6", user + "," + assistant(thinking), user},
		{"signed thinking before text stays", "claude-opus-5-6", user + "," + assistant(thinking+`,{"type":"text","text":"Blue"}`), user + "," + assistant(thinking+`,{"type":"text","text":"Blue"}`) + "," + continueTurn},
		{"dangling thinking after text is dropped", "claude-opus-5-6", user + "," + assistant(`{"type":"text","text":"Blue"},`+thinking), user + "," + assistant(`{"type":"text","text":"Blue"}`) + "," + continueTurn},
		{"blank last block is dropped", "claude-opus-5-6", user + "," + assistant(`{"type":"text","text":"Blue"},{"type":"text","text":" \n"}`), user + "," + assistant(`{"type":"text","text":"Blue"}`) + "," + continueTurn},
		{"lone blank turn becomes a user turn", "claude-opus-5-6", assistant(`{"type":"text","text":" "}`), continueTurn},
		{"blank last block is dropped where prefill works", "claude-haiku-4-5", user + "," + assistant(`{"type":"text","text":"Blue "},{"type":"text","text":" "}`), user + "," + assistant(`{"type":"text","text":"Blue"}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := cliproxyexecutor.Request{Model: tc.model, Payload: []byte(`{"model":"` + tc.model + `","max_tokens":64,"messages":[` + tc.in + `]}`)}
			body, _ := captureClaudeIssue7000(t, NewClaudeExecutor(&config.Config{}), directClaudeAPIKeyAuth(), req, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude}, "Execute")
			doc := ojson.NewDoc(body)
			// Cache markers are placed independently of the trailing turn.
			for i := range doc.Get("messages").Array() {
				for j := range doc.Get("messages." + strconv.Itoa(i) + ".content").Array() {
					_ = doc.Delete("messages." + strconv.Itoa(i) + ".content." + strconv.Itoa(j) + ".cache_control")
				}
			}
			if got := doc.Get("messages").Raw; got != "["+tc.want+"]" {
				t.Fatalf("upstream messages:\n got %s\nwant [%s]", got, tc.want)
			}
		})
	}
}

func TestClaudeExecutor_TrailingAssistantBoundaries(t *testing.T) {
	payload := []byte(`{"model":"claude-opus-5-6","max_tokens":64,"messages":[{"role":"user","content":"Hi"},{"role":"assistant","content":"Blue"}]}`)
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude}
	lastRole := func(body []byte) string {
		messages := ojson.GetBytes(body, "messages").Array()
		return messages[len(messages)-1].Get("role").String()
	}

	t.Run("OAuth request ends on a user turn", func(t *testing.T) {
		body, _ := captureClaudeIssue7000(t, NewClaudeExecutor(&config.Config{}), directClaudeOAuthAuth(), cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: payload}, opts, "Execute")
		if got := lastRole(body); got != "user" {
			t.Fatalf("last role = %q, want user: %s", got, body)
		}
	})
	t.Run("compat model keeps the caller's turns", func(t *testing.T) {
		req := cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: payload, Metadata: map[string]any{
			"cliproxy.resolved_api_key_model_info": &registry.ModelInfo{IsCompat: true},
		}}
		body, _ := captureClaudeIssue7000(t, NewClaudeExecutor(&config.Config{}), directClaudeAPIKeyAuth(), req, opts, "Execute")
		if got := lastRole(body); got != "assistant" {
			t.Fatalf("last role = %q, want assistant: %s", got, body)
		}
	})
	t.Run("payload rules see the finished conversation", func(t *testing.T) {
		cfg := &config.Config{Payload: config.PayloadConfig{Override: []config.PayloadRule{{
			Models: []config.PayloadModelRule{{Name: "*"}},
			Params: map[string]any{"messages.2.content.0.text": "Go on."},
		}}}}
		body, _ := captureClaudeIssue7000(t, NewClaudeExecutor(cfg), directClaudeAPIKeyAuth(), cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: payload}, opts, "Execute")
		if got := ojson.GetBytes(body, "messages.2.content.0.text").String(); got != "Go on." {
			t.Fatalf("payload override lost, got %q: %s", got, body)
		}
	})
}
