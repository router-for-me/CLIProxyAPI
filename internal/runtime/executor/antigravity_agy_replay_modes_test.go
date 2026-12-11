package executor

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	internalcache "github.com/router-for-me/CLIProxyAPI/v8/internal/cache"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestAGYScopedReplayRequiresClaudeAndBoundConversation(t *testing.T) {
	cfg := &config.Config{}
	cfg.Antigravity.ContentProfile = "agy"
	executor := NewAntigravityExecutor(cfg)
	for _, tc := range []struct {
		name, body string
		from, to   sdktranslator.Format
		session    string
		noOwner    bool
		want       bool
	}{
		{name: "claude with conversation", from: sdktranslator.FormatClaude, session: "fixture", want: true},
		{name: "claude without credential scope", from: sdktranslator.FormatClaude, session: "fixture", noOwner: true},
		{name: "claude absent conversation", from: sdktranslator.FormatClaude},
		{name: "claude prompt cache is not a conversation", from: sdktranslator.FormatClaude, body: `{"prompt_cache_key":"fixture"}`},
		{name: "gemini stays on legacy path", from: sdktranslator.FormatGemini, session: "fixture"},
		{name: "openai stays on legacy path", from: sdktranslator.FormatOpenAI, session: "fixture"},
		{name: "mixed projection stays on legacy path", from: sdktranslator.FormatClaude, to: sdktranslator.FormatOpenAI, session: "fixture"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := cliproxyexecutor.Options{SourceFormat: tc.from, ResponseFormat: tc.to, Headers: http.Header{"Session-Id": {tc.session}}}
			ctx := context.Background()
			if !tc.noOwner {
				ctx = internalcache.WithSignatureCacheScope(ctx, "fixture-owner")
			}
			ctx = executor.withAntigravityAGYScopedReplay(ctx, cliproxyexecutor.Request{Payload: []byte(tc.body)}, opts, "gemini-3-pro")
			_, strict := ctx.Value(antigravityAGYAggregateReplayKey{}).(string)
			if strict != tc.want {
				t.Fatalf("strict replay active=%t, want %t", strict, tc.want)
			}
		})
	}
}

func TestAGYScopedReplayAcrossTurnsAndModes(t *testing.T) {
	for _, tc := range []struct {
		name, model string
		stream      [3]bool
	}{
		{name: "aggregate-stream-aggregate", model: "gemini-3-pro", stream: [3]bool{false, true, false}},
		{name: "stream-aggregate-stream", model: "gemini-3-pro", stream: [3]bool{true, false, true}},
		{name: "unary-stream-unary", model: "gemini-3-flash", stream: [3]bool{false, true, false}},
		{name: "stream-unary-stream", model: "gemini-3-flash", stream: [3]bool{true, false, true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			internalcache.ClearAntigravityCredentialSignatures()
			internalcache.ClearAntigravityReasoningReplayCache()
			t.Cleanup(internalcache.ClearAntigravityCredentialSignatures)
			t.Cleanup(internalcache.ClearAntigravityReasoningReplayCache)
			cfg := &config.Config{}
			cfg.Antigravity.ContentProfile = "agy"
			executor := NewAntigravityExecutor(cfg)
			ctx, cancel := context.WithTimeout(cliproxyauth.WithSkipPersist(context.Background()), 15*time.Second)
			defer cancel()
			auth := newIssue7881TestAuth(t.Name())
			auth.Status = cliproxyauth.StatusActive
			registry.GetGlobalRegistry().RegisterClient(auth.ID, "antigravity", []*registry.ModelInfo{{ID: tc.model}})
			defer registry.GetGlobalRegistry().UnregisterClient(auth.ID)
			request := ojson.NewDocString(`{"max_tokens":512,"tools":[{"name":"note","input_schema":{"type":"object","properties":{}}}],"messages":[{"role":"user","content":"three-turn-fixture"}]}`)
			_ = request.Set("model", tc.model)
			sigA, sigB := strings.Repeat("r", 128), strings.Repeat("s", 128)
			wrapped := func(id string) string {
				// Omitted Arguments is exactly a caller-visible empty object.
				return fmt.Sprintf(`{"functionCall":{"name":"call_mcp_tool","id":%q,"args":{"ServerName":"tools","ToolName":"note"}}}`, id)
			}
			response := func(parts string) string {
				return fmt.Sprintf(`{"response":{"candidates":[{"content":{"role":"model","parts":[%s]},"finishReason":"STOP"}],"modelVersion":%q,"responseId":"fixture"}}`, parts, tc.model)
			}
			detachedMarker := func(sig string) string {
				return fmt.Sprintf(`{"thoughtSignature":%q,"text":""}`, sig)
			}
			turn := func(stage string, stream bool, payload string, frames string) (ojson.Result, []string, string) {
				t.Helper()
				var wire []byte
				calls := 0
				transport := roundTripperFunc(func(in *http.Request) (*http.Response, error) {
					calls++
					if calls != 1 || in.Method != http.MethodPost || (!strings.HasSuffix(in.URL.Path, ":generateContent") && !strings.HasSuffix(in.URL.Path, ":streamGenerateContent")) {
						return nil, fmt.Errorf("unexpected synthetic transport call count=%d", calls)
					}
					var err error
					wire, err = io.ReadAll(in.Body)
					if err != nil {
						return nil, err
					}
					if strings.HasSuffix(in.URL.Path, ":streamGenerateContent") {
						return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("data: " + frames + "\n\n"))}, nil
					}
					return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(frames))}, nil
				})
				manager := cliproxyauth.NewManager(nil, &cliproxyauth.FillFirstSelector{}, nil)
				manager.RegisterExecutor(executor)
				manager.SetRoundTripperProvider(issue7751StaticRTProvider{rt: transport})
				if _, err := manager.Register(ctx, auth.Clone()); err != nil {
					t.Fatalf("%s register: %v", stage, err)
				}
				opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, ResponseFormat: sdktranslator.FormatClaude, Stream: stream, Headers: http.Header{"Session-Id": {"three-turn-fixture-session"}}}
				in := cliproxyexecutor.Request{Model: tc.model, Payload: []byte(payload)}
				var toolIDs []string
				var visiblePrefix strings.Builder
				textBlocks, textDeltas, thoughtDeltas := 0, 0, 0
				collect := func(block ojson.Result) {
					if block.Get("type").String() == "tool_use" {
						if block.Get("name").String() != "note" || block.Get("id").String() == "" {
							t.Fatalf("%s invalid caller-facing tool block", stage)
						}
						toolIDs = append(toolIDs, block.Get("id").String())
					}
				}
				if stream {
					resp, err := manager.ExecuteStream(ctx, []string{"antigravity"}, in, opts)
					if err != nil {
						t.Fatalf("%s stream: %v", stage, err)
					}
					for chunk := range resp.Chunks {
						if chunk.Err != nil {
							t.Fatalf("%s stream chunk: %v", stage, chunk.Err)
						}
						for _, line := range strings.Split(string(chunk.Payload), "\n") {
							message := ojson.ParseBytes(helps.JSONPayload([]byte(line)))
							switch message.Get("type").String() {
							case "content_block_start":
								block := message.Get("content_block")
								if block.Get("type").String() == "text" && len(toolIDs) == 0 {
									textBlocks++
									visiblePrefix.WriteString(block.Get("text").String())
								}
								collect(block)
							case "content_block_delta":
								if len(toolIDs) != 0 {
									continue
								}
								switch message.Get("delta.type").String() {
								case "text_delta":
									textDeltas++
									visiblePrefix.WriteString(message.Get("delta.text").String())
								case "thinking_delta":
									thoughtDeltas++
								}
							}
						}
					}
				} else {
					resp, err := manager.Execute(ctx, []string{"antigravity"}, in, opts)
					if err != nil {
						t.Fatalf("%s call: %v", stage, err)
					}
					for _, block := range ojson.GetBytes(resp.Payload, "content").Array() {
						collect(block)
					}
				}
				if calls != 1 || len(wire) == 0 {
					t.Fatalf("%s missed actual executor egress", stage)
				}
				if stream && stage == "first" && (textBlocks != 1 || textDeltas != 2 || visiblePrefix.String() != "visible fixture prefix" || thoughtDeltas != 2) {
					t.Fatalf("want two thought deltas and two text deltas in exactly one visible text block before the tool calls; got %d thought deltas, %d text deltas, %d text blocks, prefix %q", thoughtDeltas, textDeltas, textBlocks, visiblePrefix.String())
				}
				return ojson.ParseBytes(wire), toolIDs, visiblePrefix.String()
			}
			appendPair := func(ids []string, prefix string, firstIndex int) {
				t.Helper()
				var calls, results []any
				if prefix != "" {
					calls = append(calls, map[string]any{"type": "text", "text": prefix})
				}
				for _, id := range ids {
					calls = append(calls, map[string]any{"type": "tool_use", "id": id, "name": "note", "input": map[string]any{}})
					results = append(results, map[string]any{"type": "tool_result", "tool_use_id": id, "content": "fixture-result"})
				}
				if err := request.Set(fmt.Sprintf("messages.%d", firstIndex), map[string]any{"role": "assistant", "content": calls}); err != nil {
					t.Fatal(err)
				}
				if err := request.Set(fmt.Sprintf("messages.%d", firstIndex+1), map[string]any{"role": "user", "content": results}); err != nil {
					t.Fatal(err)
				}
			}
			assertPairs := func(wire ojson.Result, want map[string]string) {
				t.Helper()
				gotCalls, gotResults := map[string]int{}, map[string]int{}
				for _, content := range wire.Get("request.contents").Array() {
					for _, part := range content.Get("parts").Array() {
						if fc := part.Get("functionCall"); fc.IsObject() {
							id := fc.Get("id").String()
							sig, exists := want[id]
							if !exists || fc.Get("name").String() != "call_mcp_tool" || fc.Get("args.ToolName").String() != "note" || part.Get("thoughtSignature").String() != sig {
								t.Fatalf("wrong replay correlation or opaque marker: expected ID=%t wrapper=%t marker=%t", exists, fc.Get("name").String() == "call_mcp_tool", part.Get("thoughtSignature").String() == sig)
							}
							gotCalls[id]++
						}
						if fr := part.Get("functionResponse"); fr.IsObject() {
							id := fr.Get("id").String()
							if _, exists := want[id]; !exists || fr.Get("name").String() != "call_mcp_tool" {
								t.Fatal("wrong replay result correlation")
							}
							gotResults[id]++
						}
					}
				}
				for id := range want {
					if gotCalls[id] != 1 || gotResults[id] != 1 {
						t.Fatalf("wrong number of paired calls and results: %d/%d", gotCalls[id], gotResults[id])
					}
				}
			}
			// Most cases exercise an inline leading signature. One streaming case
			// carries it after the complete parallel group instead.
			first := strings.Replace(wrapped("native-A"), "{", fmt.Sprintf(`{"thoughtSignature":%q,`, sigA), 1) + "," + wrapped("native-sibling")
			if tc.name == "stream-unary-stream" {
				first = wrapped("native-A") + "," + wrapped("native-sibling") + "," + detachedMarker(sigA)
			}
			firstFrames := response(first)
			if tc.stream[0] {
				prefixFrame := func(part string) string {
					doc := ojson.NewDocString(response(part))
					if err := doc.Delete("response.candidates.0.finishReason"); err != nil {
						t.Fatal(err)
					}
					return doc.String()
				}
				firstFrames = strings.Join([]string{
					prefixFrame(`{"thought":true,"text":"fixture "}`), prefixFrame(`{"thought":true,"text":"thought"}`),
					prefixFrame(`{"text":"visible "}`), prefixFrame(`{"text":"fixture prefix"}`), firstFrames,
				}, "\n\ndata: ")
			}
			_, ids, prefix := turn("first", tc.stream[0], request.String(), firstFrames)
			if len(ids) != 2 {
				t.Fatalf("first turn issued %d calls, want two", len(ids))
			}
			// The caller echoes the coalesced visible text but not hidden thinking.
			appendPair(ids, prefix, 1)
			// B's signature arrives in a detached part after the call, not before.
			second := wrapped("native-B") + "," + detachedMarker(sigB)
			wire, ids, _ := turn("second", tc.stream[1], request.String(), response(second))
			assertPairs(wire, map[string]string{"native-A": sigA, "native-sibling": ""})
			if len(ids) != 1 {
				t.Fatalf("second turn issued %d calls, want one", len(ids))
			}
			appendPair(ids, "", 3)
			wire, ids, _ = turn("third", tc.stream[2], request.String(), response(`{"text":"fixture complete"}`))
			assertPairs(wire, map[string]string{"native-A": sigA, "native-sibling": "", "native-B": sigB})
			if len(ids) != 0 {
				t.Fatal("third turn emitted an extra tool call")
			}
		})
	}
}

// The non-stream legacy replay path must observe the projected downstream
// call, because the next tool-result request carries that projected name.
// Recording the raw wrapper leaves the legacy ledger with call_mcp_tool, which
// the ordinary matcher cannot pair with the caller's history.
func TestNonStreamReplayFrameIsProjectedForLegacyAccumulator(t *testing.T) {
	const sig = "fixture-nonstream-projected-signature"
	frame := []byte(`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"thoughtSignature":"` + sig + `","functionCall":{"id":"call_1","name":"call_mcp_tool","args":{"ServerName":"tools","ToolName":"read","Arguments":{"path":"notes.txt"}}}}]}}]}}` + "\n\n")
	// A legacy (non-strict) accumulator: no AGY capture scope.
	request := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"read the notes"}]}]}}`)
	legacy := newAntigravityReasoningReplayAccumulator(antigravityReasoningReplayScope{modelName: "gemini-3-pro", sessionKey: "nonstream-legacy"}, request)
	if legacy == nil {
		t.Fatal("legacy accumulator was not created")
	}
	exec := &AntigravityExecutor{}
	exec.observeNonStreamReplayFrame(legacy, true, frame)
	var sawWrapper, sawProjected bool
	for _, item := range legacy.items {
		name := ojson.GetBytes(item, "name").String()
		switch name {
		case "call_mcp_tool":
			sawWrapper = true
		case "read":
			sawProjected = true
		}
	}
	if sawWrapper || !sawProjected {
		t.Fatalf("legacy ledger saw wrapper=%t projected=%t, want the projected downstream call only", sawWrapper, sawProjected)
	}

	// A strict accumulator keeps the original wrapped call for the AGY ledger.
	strict := newAntigravityReasoningReplayAccumulator(antigravityReasoningReplayScope{modelName: "gemini-3-pro", sessionKey: "nonstream-strict", agyCapture: true}, request)
	if strict == nil {
		t.Fatal("strict accumulator was not created")
	}
	strict.agyProjectedCalls = true
	exec.observeNonStreamReplayFrame(strict, true, frame)
	sawWrapper, sawProjected = false, false
	for _, item := range strict.items {
		switch ojson.GetBytes(item, "name").String() {
		case "call_mcp_tool":
			sawWrapper = true
		case "read":
			sawProjected = true
		}
	}
	if !sawWrapper {
		t.Fatalf("strict ledger lost the original wrapped call: %v", strict.items)
	}
}

// Without the response mapping the frame reaches the accumulator untouched.
func TestNonStreamReplayFrameIsUntouchedWithoutMapping(t *testing.T) {
	frame := []byte(`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"call_1","name":"call_mcp_tool","args":{"ServerName":"tools","ToolName":"read","Arguments":{"path":"notes.txt"}}}}]}}]}}` + "\n\n")
	request := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"read the notes"}]}]}}`)
	acc := newAntigravityReasoningReplayAccumulator(antigravityReasoningReplayScope{modelName: "gemini-3-pro", sessionKey: "nonstream-unmapped"}, request)
	if acc == nil {
		t.Fatal("accumulator was not created")
	}
	(&AntigravityExecutor{}).observeNonStreamReplayFrame(acc, false, frame)
	sawWrapper := false
	for _, item := range acc.items {
		if ojson.GetBytes(item, "name").String() == "call_mcp_tool" {
			sawWrapper = true
		}
	}
	if !sawWrapper {
		t.Fatalf("an unmapped frame was rewritten: %v", acc.items)
	}
}
