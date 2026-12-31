package executor

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func responsesInlineToolsBaselinePayload(model string) []byte {
	return []byte(`{"model":"` + model + `","stream":true,` +
		`"tools":[{"type":"function","name":"lookup","description":"Look up","parameters":{"type":"object","properties":{}}}],` +
		`"input":[` +
		`{"role":"user","content":[{"type":"input_text","text":"hi"}]},` +
		`{"type":"function_call","call_id":"c1","name":"lookup","arguments":"{}"},` +
		`{"type":"function_call_output","call_id":"c1","output":"found"}` +
		`]}`)
}

func responsesInlineToolsAddedPayload(model string) []byte {
	return []byte(`{"model":"` + model + `","stream":true,` +
		`"tools":[{"type":"function","name":"lookup","description":"Look up","parameters":{"type":"object","properties":{}}}],` +
		`"input":[` +
		`{"role":"user","content":[{"type":"input_text","text":"hi"}]},` +
		`{"type":"function_call","call_id":"c1","name":"lookup","arguments":"{}"},` +
		`{"type":"function_call_output","call_id":"c1","output":"found"},` +
		`{"type":"additional_tools","role":"developer","tools":[{"type":"function","name":"discovered","description":"New","parameters":{"type":"object","properties":{}}}]}` +
		`]}`)
}

func inlineToolsOAuthAuth() *cliproxyauth.Auth {
	return &cliproxyauth.Auth{
		ID:       "oauth-inline-tools",
		Provider: "claude",
		Metadata: map[string]any{
			"access_token": "sk-ant-oat01-inline-tools-test-token",
			"account_uuid": "11111111-2222-4333-8444-555555555555",
			"device_id":    strings.Repeat("a", 64),
		},
	}
}

func TestResponsesMidConversationAdditionalToolsUsesToolAdditionAndPreservesPrefix(t *testing.T) {
	const model = "claude-opus-5-5"
	for _, pathName := range []string{"execute", "stream"} {
		t.Run(pathName, func(t *testing.T) {
			call := responsesPlacementCalls[pathName]
			ex := NewClaudeExecutor(midSystemConfig())
			auth := inlineToolsOAuthAuth()

			baseUpstream := &midSystemUpstream{}
			if errBase := call(t, ex, baseUpstream.context(t, nil), auth, model, responsesInlineToolsBaselinePayload(model)); errBase != nil {
				t.Fatalf("baseline %s error = %v", pathName, errBase)
			}

			addedUpstream := &midSystemUpstream{}
			if errAdded := call(t, ex, addedUpstream.context(t, nil), auth, model, responsesInlineToolsAddedPayload(model)); errAdded != nil {
				t.Fatalf("added %s error = %v", pathName, errAdded)
			}

			baseTools := ojson.GetBytes(baseUpstream.body, "tools").Raw
			addedTools := ojson.GetBytes(addedUpstream.body, "tools").Raw
			if baseTools != addedTools {
				t.Fatalf("top-level tools changed after mid-conversation additional_tools:\nbase:  %s\nadded: %s", baseTools, addedTools)
			}
			if gotLen := len(ojson.GetBytes(addedUpstream.body, "tools").Array()); gotLen != 1 {
				t.Fatalf("top-level tools count = %d, want 1; tools=%s", gotLen, addedTools)
			}

			messages := ojson.GetBytes(addedUpstream.body, "messages").Array()
			last := messages[len(messages)-1]
			if last.Get("role").String() != "system" {
				t.Fatalf("last message role = %q, want system; messages=%s", last.Get("role").String(), ojson.GetBytes(addedUpstream.body, "messages").Raw)
			}
			block := last.Get("content.0")
			if block.Get("type").String() != "tool_addition" || block.Get("tool.type").String() != "tool_definition" {
				t.Fatalf("expected inline tool_addition block, got %s", block.Raw)
			}
			discoveredName := block.Get("tool.definition.name").String()
			if !helps.IsClaudeMCPToolName(discoveredName) {
				t.Fatalf("OAuth inline tool definition name = %q, want MCP alias", discoveredName)
			}
			lookupAlias := ojson.GetBytes(addedUpstream.body, "tools.0.name").String()
			if discoveredName == lookupAlias {
				t.Fatalf("inline tool alias %q collided with top-level lookup alias", discoveredName)
			}
			betas := helps.HeaderValueCaseInsensitive(addedUpstream.headers, "Anthropic-Beta")
			if !strings.Contains(betas, claudeInlineToolsBeta) {
				t.Fatalf("Anthropic-Beta = %q, want %q", betas, claudeInlineToolsBeta)
			}
			if !strings.Contains(betas, claudeMidConvToolChangesBeta) {
				t.Fatalf("Anthropic-Beta = %q, want %q", betas, claudeMidConvToolChangesBeta)
			}
		})
	}
}

func TestResponsesMidConversationAdditionalToolsOAuthRoundTripStream(t *testing.T) {
	const model = "claude-opus-5-5"
	ex := NewClaudeExecutor(midSystemConfig())
	auth := inlineToolsOAuthAuth()

	var capturedBody []byte
	var capturedAlias string
	gin.SetMode(gin.TestMode)
	ginCtx, _ := gin.CreateTestContext(nil)
	ginCtx.Request = httptest_NewRequest()
	ginCtx.Request.Header = make(http.Header)
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		payload, errRead := io.ReadAll(req.Body)
		if errRead != nil {
			t.Fatal(errRead)
		}
		capturedBody = payload
		msgs := ojson.GetBytes(payload, "messages").Array()
		capturedAlias = msgs[len(msgs)-1].Get("content.0.tool.definition.name").String()
		sse := strings.Join([]string{
			`event: message_start` + "\n" + `data: {"type":"message_start","message":{"id":"msg_inline_1","type":"message","role":"assistant","model":"claude-opus-5-5","content":[],"stop_reason":null,"usage":{"input_tokens":10,"output_tokens":0}}}`,
			`event: content_block_start` + "\n" + `data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_inline_1","name":"` + capturedAlias + `","input":{}}}`,
			`event: content_block_delta` + "\n" + `data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{}"}}`,
			`event: content_block_stop` + "\n" + `data: {"type":"content_block_stop","index":0}`,
			`event: message_delta` + "\n" + `data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":5}}`,
			`event: message_stop` + "\n" + `data: {"type":"message_stop"}`,
		}, "\n\n") + "\n\n"
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(sse)),
			Request:    req,
		}, nil
	})
	ctx := context.WithValue(context.Background(), "gin", ginCtx)
	ctx = context.WithValue(ctx, "cliproxy.roundtripper", http.RoundTripper(transport))

	res, errStream := ex.ExecuteStream(ctx, auth,
		cliproxyexecutor.Request{Model: model, Payload: responsesInlineToolsAddedPayload(model)},
		cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse, Stream: true})
	if errStream != nil {
		t.Fatalf("ExecuteStream() error = %v", errStream)
	}
	var allChunks strings.Builder
	for chunk := range res.Chunks {
		if chunk.Err != nil {
			t.Fatalf("stream chunk error = %v", chunk.Err)
		}
		allChunks.Write(chunk.Payload)
	}
	if !helps.IsClaudeMCPToolName(capturedAlias) {
		t.Fatalf("captured inline alias = %q, want MCP alias; body=%s", capturedAlias, capturedBody)
	}
	if !strings.Contains(allChunks.String(), `"name":"discovered"`) {
		t.Fatalf("expected restored tool call name \"discovered\" in stream output, got: %s", allChunks.String())
	}
}

func TestResponsesMidConversationAdditionalToolsMultiTurnOAuthPrefixAndCompaction(t *testing.T) {
	const model = "claude-opus-5-5"
	ex := NewClaudeExecutor(midSystemConfig())
	auth := inlineToolsOAuthAuth()

	turn2Payload := responsesInlineToolsAddedPayload(model)
	turn3Payload := []byte(`{"model":"` + model + `","stream":true,` +
		`"tools":[{"type":"function","name":"lookup","description":"Look up","parameters":{"type":"object","properties":{}}}],` +
		`"input":[` +
		`{"role":"user","content":[{"type":"input_text","text":"hi"}]},` +
		`{"type":"function_call","call_id":"c1","name":"lookup","arguments":"{}"},` +
		`{"type":"function_call_output","call_id":"c1","output":"found"},` +
		`{"type":"additional_tools","role":"developer","tools":[{"type":"function","name":"discovered","description":"New","parameters":{"type":"object","properties":{}}}]},` +
		`{"type":"function_call","call_id":"c2","name":"discovered","arguments":"{}"},` +
		`{"type":"function_call_output","call_id":"c2","output":"ok"},` +
		`{"type":"additional_tools","role":"developer","tools":[{"type":"function","name":"second_tool","description":"Second","parameters":{"type":"object","properties":{}}}]}` +
		`]}`)

	u2 := &midSystemUpstream{}
	if err2 := responsesPlacementCalls["execute"](t, ex, u2.context(t, nil), auth, model, turn2Payload); err2 != nil {
		t.Fatalf("turn 2 execute error = %v", err2)
	}
	u3 := &midSystemUpstream{}
	if err3 := responsesPlacementCalls["execute"](t, ex, u3.context(t, nil), auth, model, turn3Payload); err3 != nil {
		t.Fatalf("turn 3 execute error = %v", err3)
	}

	if ojson.GetBytes(u2.body, "tools").Raw != ojson.GetBytes(u3.body, "tools").Raw {
		t.Fatalf("top-level tools[] changed between turn 2 and turn 3:\nt2=%s\nt3=%s", ojson.GetBytes(u2.body, "tools").Raw, ojson.GetBytes(u3.body, "tools").Raw)
	}
	t2Msgs := ojson.GetBytes(u2.body, "messages").Array()
	t3Msgs := ojson.GetBytes(u3.body, "messages").Array()
	discoveredAliasT2 := t2Msgs[len(t2Msgs)-1].Get("content.0.tool.definition.name").String()
	discoveredAliasT3 := t3Msgs[len(t2Msgs)-1].Get("content.0.tool.definition.name").String()
	if discoveredAliasT2 == "" || discoveredAliasT2 != discoveredAliasT3 {
		t.Fatalf("discovered alias drifted between turns: %q vs %q", discoveredAliasT2, discoveredAliasT3)
	}
	// Historical tool_use calling discovered must use the exact same MCP alias.
	toolUseName := t3Msgs[len(t2Msgs)].Get("content.0.name").String()
	if toolUseName != discoveredAliasT3 {
		t.Fatalf("replayed tool_use name = %q, want %q", toolUseName, discoveredAliasT3)
	}
	secondAlias := t3Msgs[len(t3Msgs)-1].Get("content.0.tool.definition.name").String()
	if !helps.IsClaudeMCPToolName(secondAlias) || secondAlias == discoveredAliasT3 {
		t.Fatalf("second_tool alias = %q, want distinct MCP alias", secondAlias)
	}
	// Verify forced tool_choice targeting an inline-added tool receives the same MCP alias
	// on a model that preserves forced tool_choice (Claude 5.5 downgrades forced tool_choice to auto).
	uForced := &midSystemUpstream{}
	forcedPayload := []byte(`{"model":"claude-opus-5","stream":true,"tool_choice":{"type":"function","name":"discovered"},` +
		`"tools":[{"type":"function","name":"lookup","description":"Look up","parameters":{"type":"object","properties":{}}}],` +
		`"input":[` +
		`{"role":"user","content":[{"type":"input_text","text":"hi"}]},` +
		`{"type":"additional_tools","role":"developer","tools":[{"type":"function","name":"discovered","description":"New","parameters":{"type":"object","properties":{}}}]}` +
		`]}`)
	if errForced := responsesPlacementCalls["execute"](t, ex, uForced.context(t, nil), auth, "claude-opus-5", forcedPayload); errForced != nil {
		t.Fatalf("forced tool_choice execute error = %v", errForced)
	}
	forcedMsgs := ojson.GetBytes(uForced.body, "messages").Array()
	forcedInlineAlias := forcedMsgs[len(forcedMsgs)-1].Get("content.0.tool.definition.name").String()
	if tcName := ojson.GetBytes(uForced.body, "tool_choice.name").String(); tcName != forcedInlineAlias || !helps.IsClaudeMCPToolName(tcName) {
		t.Fatalf("tool_choice.name = %q, want inline MCP alias %q", tcName, forcedInlineAlias)
	}

	// Compaction tool-definition check must also recognize inline-only tool definitions.
	inlineOnlyBody := []byte(`{"messages":[{"role":"user","content":"hi"},{"role":"system","content":[{"type":"tool_addition","tool":{"type":"tool_definition","definition":{"name":"discovered","input_schema":{"type":"object"}}}}]}]}`)
	if !claudeBodyHasToolDefinitions(inlineOnlyBody) || !claudeDocHasToolDefinitions(ojson.NewDoc(inlineOnlyBody)) {
		t.Fatal("expected claude*HasToolDefinitions to detect inline tool_addition definitions")
	}
}

func TestResponsesMidConversationAdditionalToolsCompactionExecuteEndToEnd(t *testing.T) {
	upstream := &midSystemUpstream{}
	ex := NewClaudeExecutor(midSystemConfig())
	auth := inlineToolsOAuthAuth()
	payload := []byte(`{"model":"claude-opus-5-5","stream":false,"input":[` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"Check the build next."}]},` +
		`{"type":"additional_tools","role":"developer","tools":[{"type":"function","name":"check_build","description":"Check build","parameters":{"type":"object","properties":{}}}]},` +
		`{"type":"function_call","call_id":"call_1","name":"check_build","arguments":"{}"},` +
		`{"type":"function_call_output","call_id":"call_1","output":"build ok"},` +
		`{"type":"compaction_trigger"}]}`)

	resp, errExec := ex.Execute(upstream.context(t, nil), auth, cliproxyexecutor.Request{
		Model:   "claude-opus-5-5",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		ResponseFormat:  sdktranslator.FormatOpenAIResponse,
		OriginalRequest: payload,
	})
	if errExec != nil {
		t.Fatalf("Execute() compaction error = %v", errExec)
	}
	outputs := ojson.GetBytes(resp.Payload, "output").Array()
	if len(outputs) != 1 || outputs[0].Get("type").String() != "compaction" {
		t.Fatalf("compaction output = %s, want single compaction item", resp.Payload)
	}
	summary, errUnseal := helps.UnsealAntigravityCompaction(outputs[0].Get("encrypted_content").String())
	if errUnseal != nil || summary != "ok" {
		t.Fatalf("unsealed compaction summary = (%q, %v), want (%q, nil)", summary, errUnseal, "ok")
	}
	if !bytes.Contains(upstream.body, []byte(`"type":"tool_addition"`)) {
		t.Fatalf("compaction request dropped inline tool_addition: %s", upstream.body)
	}
	if !bytes.Contains(upstream.body, []byte(`"type":"tool_use"`)) || !bytes.Contains(upstream.body, []byte(`"type":"tool_result"`)) {
		t.Fatalf("compaction request flattened tool history despite inline definition: %s", upstream.body)
	}
	var inlineAlias, toolUseName string
	for _, msg := range ojson.GetBytes(upstream.body, "messages").Array() {
		for _, part := range msg.Get("content").Array() {
			switch part.Get("type").String() {
			case "tool_addition":
				inlineAlias = part.Get("tool.definition.name").String()
			case "tool_use":
				toolUseName = part.Get("name").String()
			}
		}
	}
	if !helps.IsClaudeMCPToolName(inlineAlias) || toolUseName != inlineAlias {
		t.Fatalf("compaction inline alias = %q, tool_use name = %q, want matching MCP alias", inlineAlias, toolUseName)
	}
	if got := ojson.GetBytes(upstream.body, "tool_choice.type").String(); got != "none" {
		t.Fatalf("compaction tool_choice.type = %q, want none; body=%s", got, upstream.body)
	}
	if beta := helps.HeaderValueCaseInsensitive(upstream.headers, "Anthropic-Beta"); !strings.Contains(beta, claudeInlineToolsBeta) {
		t.Fatalf("compaction Anthropic-Beta = %q, want %s", beta, claudeInlineToolsBeta)
	}
}

func TestResponsesMidConversationAdditionalToolsFirstPartyAPIKeyPreservesTopLevelSystemAndCachePrefix(t *testing.T) {
	const model = "claude-opus-5-5"
	ex := NewClaudeExecutor(midSystemConfig())
	auth := responsesPlacementAuth(map[string]string{
		"cloak_mode": "always",
	})
	basePayload := []byte(`{"model":"` + model + `","stream":true,"instructions":"You are a concise assistant.",` +
		`"tools":[{"type":"function","name":"lookup","description":"Look up","parameters":{"type":"object","properties":{}}}],` +
		`"input":[{"role":"user","content":[{"type":"input_text","text":"hi"}]}]}`)
	addedPayload := []byte(`{"model":"` + model + `","stream":true,"instructions":"You are a concise assistant.",` +
		`"tools":[{"type":"function","name":"lookup","description":"Look up","parameters":{"type":"object","properties":{}}}],` +
		`"input":[` +
		`{"role":"user","content":[{"type":"input_text","text":"hi"}]},` +
		`{"type":"additional_tools","role":"developer","tools":[{"type":"function","name":"discovered","description":"New","parameters":{"type":"object","properties":{}}}]}` +
		`]}`)

	uBase := &midSystemUpstream{}
	uAdded := &midSystemUpstream{}
	if errBase := responsesPlacementCalls["execute"](t, ex, uBase.context(t, nil), auth, model, basePayload); errBase != nil {
		t.Fatalf("base execute error = %v", errBase)
	}
	if errAdded := responsesPlacementCalls["execute"](t, ex, uAdded.context(t, nil), auth, model, addedPayload); errAdded != nil {
		t.Fatalf("added execute error = %v", errAdded)
	}

	if ojson.GetBytes(uBase.body, "tools").Raw != ojson.GetBytes(uAdded.body, "tools").Raw {
		t.Fatalf("top-level tools[] changed on first-party API key:\nbase=%s\nadded=%s",
			ojson.GetBytes(uBase.body, "tools").Raw, ojson.GetBytes(uAdded.body, "tools").Raw)
	}
	baseSystem := ojson.GetBytes(uBase.body, "system").Raw
	addedSystem := ojson.GetBytes(uAdded.body, "system").Raw
	if !strings.Contains(baseSystem, "You are a concise assistant.") {
		t.Fatalf("expected caller instructions in top-level system[] on baseline: %s", baseSystem)
	}
	if baseSystem != addedSystem {
		t.Fatalf("top-level system[] drifted after appending inline tool_addition:\nbase=%s\nadded=%s", baseSystem, addedSystem)
	}
	baseMsgs := ojson.GetBytes(uBase.body, "messages").Array()
	addedMsgs := ojson.GetBytes(uAdded.body, "messages").Array()
	if len(baseMsgs) != 1 || len(addedMsgs) != 2 {
		t.Fatalf("messages lens = base:%d added:%d, want 1 and 2", len(baseMsgs), len(addedMsgs))
	}
	if baseMsgs[0].Raw != addedMsgs[0].Raw {
		t.Fatalf("messages[0] (including cache breakpoint) drifted:\nbase=%s\nadded=%s", baseMsgs[0].Raw, addedMsgs[0].Raw)
	}
	if addedMsgs[1].Get("role").String() != "system" ||
		addedMsgs[1].Get("content.0.type").String() != "tool_addition" ||
		addedMsgs[1].Get("content.0.tool.definition.name").String() != "discovered" {
		t.Fatalf("messages[1] = %s, want inline tool_addition for discovered", addedMsgs[1].Raw)
	}
}

func TestResponsesMidConversationAdditionalToolsFallbackMatrix(t *testing.T) {
	tests := []struct {
		name       string
		model      string
		auth       *cliproxyauth.Auth
		cfg        *config.Config
		call       string
		expectCall bool
	}{
		{
			name:       "legacy model",
			model:      "claude-sonnet-4-5",
			auth:       inlineToolsOAuthAuth(),
			cfg:        midSystemConfig(),
			call:       "execute",
			expectCall: true,
		},
		{
			name:       "sonnet-5 without mid-conversation-tool-changes",
			model:      "claude-sonnet-5",
			auth:       inlineToolsOAuthAuth(),
			cfg:        midSystemConfig(),
			call:       "execute",
			expectCall: true,
		},
		{
			name:       "uncloaked api key",
			model:      "claude-opus-5-5",
			auth:       responsesPlacementAuth(map[string]string{"cloak_mode": "never"}),
			cfg:        midSystemConfig(),
			call:       "execute",
			expectCall: true,
		},
		{
			name:       "custom base URL gateway",
			model:      "claude-opus-5-5",
			auth:       responsesPlacementAuth(map[string]string{"base_url": "https://gateway.example.invalid"}),
			cfg:        midSystemConfig(),
			call:       "execute",
			expectCall: true,
		},
		{
			name:       "rebuild mid system message enabled",
			model:      "claude-opus-5-5",
			auth:       responsesPlacementAuth(map[string]string{"rebuild_mid_system_message": "true"}),
			cfg:        midSystemConfig(),
			call:       "execute",
			expectCall: true,
		},
		{
			name:  "inline-tools beta stripped by operator",
			model: "claude-opus-5-5",
			auth:  inlineToolsOAuthAuth(),
			cfg: &config.Config{
				ClaudeHeaderDefaults: config.ClaudeHeaderDefaults{
					AnthropicBetaStrip: []string{claudeInlineToolsBeta},
				},
			},
			call:       "execute",
			expectCall: true,
		},
		{
			name:       "upstream count_tokens keeps top-level tools",
			model:      "claude-opus-5-5",
			auth:       inlineToolsOAuthAuth(),
			cfg:        midSystemConfig(),
			call:       "count_tokens",
			expectCall: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			upstream := &midSystemUpstream{}
			ex := NewClaudeExecutor(tc.cfg)
			if errCall := responsesPlacementCalls[tc.call](t, ex, upstream.context(t, nil), tc.auth, tc.model, responsesInlineToolsAddedPayload(tc.model)); errCall != nil {
				t.Fatalf("%s error = %v", tc.call, errCall)
			}
			if tc.expectCall && !upstream.called {
				t.Fatal("expected request to reach upstream")
			}
			if gotLen := len(ojson.GetBytes(upstream.body, "tools").Array()); gotLen != 2 {
				t.Fatalf("fallback top-level tools count = %d, want 2; body=%s", gotLen, upstream.body)
			}
			if strings.Contains(string(upstream.body), `"tool_addition"`) {
				t.Fatalf("fallback body must not contain tool_addition; body=%s", upstream.body)
			}
		})
	}
}
