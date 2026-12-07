package helps

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestCompactionPluginPromptOverrideAndSafeJSONEscaping(t *testing.T) {
	source := []byte(`{"model":"claude-sonnet-5","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"Fix build error in internal/app.go"}]},{"type":"compaction_trigger"}]}`)
	customPrompt := "Preserve constraints, file paths, and \"exact\" errors.\nList pending tasks."

	prepared := PrepareAntigravityCompactionSummaryPayloadWithPrompt(source, "claude-sonnet-5", customPrompt)
	if !ojson.ValidBytes(prepared) {
		t.Fatalf("prepared payload is not valid JSON: %s", string(prepared))
	}
	input := ojson.GetBytesNoCopy(prepared, "input")
	if !input.IsArray() || len(input.Array()) != 2 {
		t.Fatalf("input len = %d, want 2; payload = %s", len(input.Array()), string(prepared))
	}
	gotPrompt := input.Array()[1].Get("content.0.text").String()
	if gotPrompt != customPrompt {
		t.Fatalf("summary prompt = %q, want %q", gotPrompt, customPrompt)
	}
	if strings.Contains(string(prepared), DefaultCompactionSummaryPrompt) {
		t.Fatalf("default prompt leaked into overridden summary payload: %s", string(prepared))
	}
}

func TestCompactionPluginTakeoverSealingAndReplay(t *testing.T) {
	customCapsule := "my-plugin-compact-v1:opaque-token-123"
	customItemID := "cmp_myplugin_1"
	customRespID := "resp_myplugin_1"

	hooks := &cliproxyexecutor.CompactionHooks{
		Compact: func(_ context.Context, req cliproxyexecutor.CompactionHookRequest) cliproxyexecutor.CompactionHookResponse {
			if req.Provider != "claude" || req.BaseModel != "claude-sonnet-5" || req.DefaultSummaryPrompt != DefaultCompactionSummaryPrompt {
				t.Errorf("unexpected Compact request: %+v", req)
			}
			return cliproxyexecutor.CompactionHookResponse{
				Handled:          true,
				EncryptedContent: customCapsule,
				ItemID:           customItemID,
				ResponseID:       customRespID,
				Headers:          http.Header{"X-Compaction-Plugin": []string{"custom"}},
				Usage: &cliproxyexecutor.CompactionUsage{
					InputTokens:     120,
					OutputTokens:    45,
					TotalTokens:     165,
					CachedTokens:    30,
					ReasoningTokens: 5,
				},
			}
		},
		Expand: func(_ context.Context, req cliproxyexecutor.CompactionExpandHookRequest) cliproxyexecutor.CompactionExpandHookResponse {
			if req.EncryptedContent == customCapsule {
				return cliproxyexecutor.CompactionExpandHookResponse{
					Handled: true,
					Summary: "Expanded summary from custom plugin capsule",
				}
			}
			return cliproxyexecutor.CompactionExpandHookResponse{}
		},
	}

	source := []byte(`{"model":"claude-sonnet-5","input":[{"type":"message","role":"user","content":"hello"},{"type":"compaction_trigger"}]}`)
	req := cliproxyexecutor.Request{Model: "claude-sonnet-5", Payload: source}
	opts := cliproxyexecutor.Options{
		SourceFormat:    "openai-response",
		CompactionHooks: hooks,
	}

	decision := EvaluatePluginCompaction(context.Background(), "claude", req, opts, "claude-sonnet-5", source)
	if !decision.Handled || decision.EncryptedContent != customCapsule {
		t.Fatalf("decision = %+v, want Handled with custom capsule", decision)
	}

	resp, errBuild := BuildPluginCompactionResponse(context.Background(), nil, nil, "claude", req, opts, "claude-sonnet-5", decision)
	if errBuild != nil {
		t.Fatalf("BuildPluginCompactionResponse error = %v", errBuild)
	}
	if gotID := ojson.GetBytesNoCopy(resp.Payload, "id").String(); gotID != customRespID {
		t.Fatalf("response id = %q, want %q", gotID, customRespID)
	}
	if gotItemID := ojson.GetBytesNoCopy(resp.Payload, "output.0.id").String(); gotItemID != customItemID {
		t.Fatalf("item id = %q, want %q", gotItemID, customItemID)
	}
	if gotCapsule := ojson.GetBytesNoCopy(resp.Payload, "output.0.encrypted_content").String(); gotCapsule != customCapsule {
		t.Fatalf("encrypted_content = %q, want %q", gotCapsule, customCapsule)
	}

	// Streaming chunks must preserve custom ResponseID and ItemID instead of minting cmp_ag_compact_.
	chunks, errChunks := BuildResponsesCompactionStreamChunksFromResponse("claude-sonnet-5", resp.Payload)
	if errChunks != nil {
		t.Fatalf("BuildResponsesCompactionStreamChunksFromResponse error = %v", errChunks)
	}
	joined := bytes.Join(chunks, nil)
	if !bytes.Contains(joined, []byte(customItemID)) || !bytes.Contains(joined, []byte(customRespID)) {
		t.Fatalf("stream chunks did not preserve custom IDs: %s", string(joined))
	}

	// Replay turn with both plugin capsule and an unknown foreign capsule:
	// plugin capsule must expand, unknown foreign capsule must still be dropped.
	replayPayload := []byte(`{"model":"claude-sonnet-5","input":[{"type":"compaction","id":"cmp_myplugin_1","encrypted_content":"my-plugin-compact-v1:opaque-token-123"},{"type":"compaction","id":"cmp_unknown","encrypted_content":"foreign-unknown"},{"type":"message","role":"user","content":"next step"}]}`)
	replayReq := cliproxyexecutor.Request{Model: "claude-sonnet-5", Payload: replayPayload}
	replayOpts := cliproxyexecutor.Options{
		SourceFormat:    "openai-response",
		OriginalRequest: replayPayload,
		CompactionHooks: hooks,
	}
	if errExpand := ExpandResponsesCompactionCapsulesWithContext(context.Background(), &replayReq, &replayOpts, "claude"); errExpand != nil {
		t.Fatalf("ExpandResponsesCompactionCapsulesWithContext error = %v", errExpand)
	}
	replayInput := ojson.GetBytesNoCopy(replayReq.Payload, "input").Array()
	if len(replayInput) != 2 {
		t.Fatalf("replay input len = %d, want 2 (expanded plugin + user; foreign dropped): %s", len(replayInput), string(replayReq.Payload))
	}
	if got := replayInput[0].Get("content.0.text").String(); !strings.Contains(got, "Expanded summary from custom plugin capsule") {
		t.Fatalf("expanded text = %q, want plugin summary", got)
	}

	// Native passthrough route (ExpandRecognizedResponsesCompactionCapsulesWithContext) must expand plugin capsule
	// while keeping foreign/native OpenAI compaction items intact.
	nativeReq := cliproxyexecutor.Request{Model: "gpt-5.4", Payload: replayPayload}
	nativeOpts := cliproxyexecutor.Options{
		SourceFormat:    "openai-response",
		OriginalRequest: replayPayload,
		CompactionHooks: hooks,
	}
	if errExpand := ExpandRecognizedResponsesCompactionCapsulesWithContext(context.Background(), &nativeReq, &nativeOpts, "codex"); errExpand != nil {
		t.Fatalf("ExpandRecognizedResponsesCompactionCapsulesWithContext error = %v", errExpand)
	}
	nativeInput := ojson.GetBytesNoCopy(nativeReq.Payload, "input").Array()
	if len(nativeInput) != 3 {
		t.Fatalf("native replay input len = %d, want 3 (expanded plugin + preserved native/foreign + user): %s", len(nativeInput), string(nativeReq.Payload))
	}
	if nativeInput[1].Get("type").String() != "compaction" || nativeInput[1].Get("encrypted_content").String() != "foreign-unknown" {
		t.Fatalf("native replay did not preserve unrecognized compaction item: %s", nativeInput[1].Raw)
	}
}

func TestCompactionPluginDefaultItemIDPreventsCoreCollision(t *testing.T) {
	hooks := &cliproxyexecutor.CompactionHooks{
		Compact: func(_ context.Context, _ cliproxyexecutor.CompactionHookRequest) cliproxyexecutor.CompactionHookResponse {
			return cliproxyexecutor.CompactionHookResponse{
				Handled:          true,
				EncryptedContent: "custom-plugin-v1:opaque-no-id",
			}
		},
	}
	source := []byte(`{"model":"gpt-5.4","input":[{"type":"message","role":"user","content":"hi"},{"type":"compaction_trigger"}]}`)
	req := cliproxyexecutor.Request{Model: "gpt-5.4", Payload: source}
	opts := cliproxyexecutor.Options{SourceFormat: "openai-response", CompactionHooks: hooks}

	decision := EvaluatePluginCompaction(context.Background(), "codex", req, opts, "gpt-5.4", source)
	resp, errBuild := BuildPluginCompactionResponse(context.Background(), nil, nil, "codex", req, opts, "gpt-5.4", decision)
	if errBuild != nil {
		t.Fatalf("BuildPluginCompactionResponse error = %v", errBuild)
	}
	itemID := ojson.GetBytesNoCopy(resp.Payload, "output.0.id").String()
	if !strings.HasPrefix(itemID, pluginCompactionItemIDPrefix) {
		t.Fatalf("default plugin item id = %q, want prefix %q", itemID, pluginCompactionItemIDPrefix)
	}
	// Without plugin hooks loaded, native passthrough must NOT misclassify this item as a corrupted core AES-GCM capsule.
	replayPayload := []byte(`{"model":"gpt-5.4","input":[` + ojson.GetBytesNoCopy(resp.Payload, "output.0").Raw + `,{"type":"message","role":"user","content":"next"}]}`)
	replayReq := cliproxyexecutor.Request{Model: "gpt-5.4", Payload: replayPayload}
	replayOpts := cliproxyexecutor.Options{OriginalRequest: replayPayload}
	if errExpand := ExpandRecognizedResponsesCompactionCapsulesWithContext(context.Background(), &replayReq, &replayOpts, "codex"); errExpand != nil {
		t.Fatalf("native passthrough misclassified plugin item as corrupted core capsule: %v", errExpand)
	}
}

func TestCompactionPluginSummaryBodySanitizationRejectionAndReplacementMemo(t *testing.T) {
	sanitized, errSanitize := SanitizePluginCompactionSummaryBody([]byte(`{"stream":true,"input":[{"type":"message","role":"user","content":"hi"},{"type":"compaction_trigger"}]}`), "claude-sonnet-5")
	if errSanitize != nil {
		t.Fatalf("SanitizePluginCompactionSummaryBody error = %v", errSanitize)
	}
	if HasResponsesCompactionTrigger(sanitized) {
		t.Fatalf("compaction_trigger was not stripped: %s", string(sanitized))
	}
	if ojson.GetBytesNoCopy(sanitized, "stream").Bool() {
		t.Fatalf("stream was not forced false: %s", string(sanitized))
	}
	if gotModel := ojson.GetBytesNoCopy(sanitized, "model").String(); gotModel != "claude-sonnet-5" {
		t.Fatalf("model = %q, want claude-sonnet-5", gotModel)
	}

	rejectErr := PluginCompactionRejectionError(cliproxyexecutor.CompactionHookResponse{
		Handled:          true,
		Reject:           true,
		RejectStatusCode: http.StatusUnprocessableEntity,
		RejectMessage:    "cannot compact yet",
	})
	hookErr, ok := rejectErr.(*CompactionHookError)
	if !ok {
		t.Fatalf("rejectErr type = %T, want *CompactionHookError", rejectErr)
	}
	if hookErr.StatusCode() != http.StatusUnprocessableEntity || !hookErr.IsRequestScoped() || !hookErr.IsRequestStop() {
		t.Fatalf("hookErr = %+v, want 422 request-scoped request-stop", hookErr)
	}

	// Verify 1-to-N ReplacementItems AND per-request memoization across req.Payload and opts.OriginalRequest.
	expandCalls := 0
	hooks := &cliproxyexecutor.CompactionHooks{
		Expand: func(_ context.Context, req cliproxyexecutor.CompactionExpandHookRequest) cliproxyexecutor.CompactionExpandHookResponse {
			expandCalls++
			return cliproxyexecutor.CompactionExpandHookResponse{
				Handled: true,
				ReplacementItems: [][]byte{
					[]byte(`{"type":"message","role":"developer","content":[{"type":"input_text","text":"part-1"}]}`),
					[]byte(`{"type":"message","role":"developer","content":[{"type":"input_text","text":"part-2"}]}`),
				},
			}
		},
	}
	reqPayload := []byte(`{"model":"claude-sonnet-5","input":[{"type":"compaction","id":"cmp_p1","encrypted_content":"tok-1"},{"type":"message","role":"user","content":"go"}]}`)
	origPayload := []byte(`{"model":"claude-sonnet-5","metadata":{"x":1},"input":[{"type":"compaction","id":"cmp_p1","encrypted_content":"tok-1"},{"type":"message","role":"user","content":"go"}]}`)
	req := cliproxyexecutor.Request{Model: "claude-sonnet-5", Payload: reqPayload}
	opts := cliproxyexecutor.Options{OriginalRequest: origPayload, CompactionHooks: hooks}
	if errExpand := ExpandResponsesCompactionCapsulesWithContext(context.Background(), &req, &opts, "claude"); errExpand != nil {
		t.Fatalf("ExpandResponsesCompactionCapsulesWithContext error = %v", errExpand)
	}
	if expandCalls != 1 {
		t.Fatalf("expandCalls = %d, want 1 (memoized across req.Payload and opts.OriginalRequest)", expandCalls)
	}
	items := ojson.GetBytesNoCopy(req.Payload, "input").Array()
	if len(items) != 3 || items[0].Get("content.0.text").String() != "part-1" || items[1].Get("content.0.text").String() != "part-2" {
		t.Fatalf("expanded items = %s, want 3 items (part-1, part-2, go)", string(req.Payload))
	}
}

func TestExpandResponsesCompactionCapsules_MemoizesByFullRawItem(t *testing.T) {
	expandCalls := 0
	hooks := &cliproxyexecutor.CompactionHooks{
		Expand: func(_ context.Context, req cliproxyexecutor.CompactionExpandHookRequest) cliproxyexecutor.CompactionExpandHookResponse {
			expandCalls++
			ns := ojson.GetBytesNoCopy(req.RawItem, "namespace").String()
			return cliproxyexecutor.CompactionExpandHookResponse{
				Handled: true,
				Summary: "summary-" + ns,
			}
		},
	}
	// Item 0 and Item 1 share id and encrypted_content but differ in "namespace"; Item 2 is byte-identical to Item 0.
	payload := []byte(`{"model":"claude-sonnet-5","input":[{"type":"compaction","id":"cmp_same","encrypted_content":"tok-same","namespace":"alpha"},{"type":"compaction","id":"cmp_same","encrypted_content":"tok-same","namespace":"beta"},{"type":"compaction","id":"cmp_same","encrypted_content":"tok-same","namespace":"alpha"}]}`)
	req := cliproxyexecutor.Request{Model: "claude-sonnet-5", Payload: payload}
	opts := cliproxyexecutor.Options{CompactionHooks: hooks}

	if errExpand := ExpandResponsesCompactionCapsulesWithContext(context.Background(), &req, &opts, "claude"); errExpand != nil {
		t.Fatalf("ExpandResponsesCompactionCapsulesWithContext error = %v", errExpand)
	}
	if expandCalls != 2 {
		t.Fatalf("expandCalls = %d, want 2 (distinct raw items must not collide, identical raw item reuses cache)", expandCalls)
	}
	items := ojson.GetBytesNoCopy(req.Payload, "input").Array()
	if len(items) != 3 {
		t.Fatalf("expanded input len = %d, want 3", len(items))
	}
	if !strings.Contains(items[0].Get("content.0.text").String(), "summary-alpha") ||
		!strings.Contains(items[1].Get("content.0.text").String(), "summary-beta") ||
		!strings.Contains(items[2].Get("content.0.text").String(), "summary-alpha") {
		t.Fatalf("expanded summaries = [%q, %q, %q], want alpha/beta/alpha",
			items[0].Get("content.0.text").String(),
			items[1].Get("content.0.text").String(),
			items[2].Get("content.0.text").String())
	}
}

func TestBuildResponsesCompactionResponseFromSummaryWithHooks_OverridePreservesCompactIDs(t *testing.T) {
	summaryPayload := []byte(`{"id":"resp_summary_inner","object":"response","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"override summary text"}]}],"usage":{"input_tokens":14,"output_tokens":6,"total_tokens":20}}`)
	decision := cliproxyexecutor.CompactionHookResponse{
		Handled:       true,
		SummaryPrompt: "custom prompt",
		ResponseID:    "resp_override_custom_1",
		ItemID:        "cmp_override_custom_1",
	}
	opts := cliproxyexecutor.Options{
		CompactionHooks: &cliproxyexecutor.CompactionHooks{
			Seal: func(_ context.Context, req cliproxyexecutor.CompactionSealHookRequest) cliproxyexecutor.CompactionSealHookResponse {
				return cliproxyexecutor.CompactionSealHookResponse{
					Handled:          true,
					EncryptedContent: "sealed:" + req.Summary,
					ResponseID:       "resp_seal_fallback",
					ItemID:           "cmp_seal_fallback",
				}
			},
		},
	}
	respBytes, errBuild := BuildResponsesCompactionResponseFromSummaryWithHooks(context.Background(), "codex", "gpt-6-astra", "gpt-6-astra", opts, decision, summaryPayload)
	if errBuild != nil {
		t.Fatalf("BuildResponsesCompactionResponseFromSummaryWithHooks() error = %v", errBuild)
	}
	if got := ojson.GetBytesNoCopy(respBytes, "id").String(); got != "resp_override_custom_1" {
		t.Fatalf("response id = %q, want resp_override_custom_1", got)
	}
	if got := ojson.GetBytesNoCopy(respBytes, "output.0.id").String(); got != "cmp_override_custom_1" {
		t.Fatalf("item id = %q, want cmp_override_custom_1", got)
	}

	// Streaming chunks derived from the response must preserve the same IDs.
	chunks, errChunks := BuildResponsesCompactionStreamChunksFromResponse("gpt-6-astra", respBytes)
	if errChunks != nil {
		t.Fatalf("BuildResponsesCompactionStreamChunksFromResponse() error = %v", errChunks)
	}
	joined := string(bytes.Join(chunks, nil))
	if !strings.Contains(joined, `"id":"resp_override_custom_1"`) || !strings.Contains(joined, `"id":"cmp_override_custom_1"`) {
		t.Fatalf("SSE chunks did not preserve override IDs: %s", joined)
	}
}
