package executor

import (
	"context"
	"net/http"
	"testing"

	"github.com/MoeForge/moego/ojson"
	internalcache "github.com/router-for-me/CLIProxyAPI/v8/internal/cache"
	internalsignature "github.com/router-for-me/CLIProxyAPI/v8/internal/signature"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestAntigravityReasoningReplay_ServerSideToolSignatureNotBoundToFunctionCall(t *testing.T) {
	const (
		toolCallSig = "ErUDCrIDCAISrQMBEU0yD9ECvDhSY1DQJNUGafArdfd2mDfO8VQq7XjLx/91zESuo0QPSdkRFWkLeVIocSQmQULonYMOJcs6XDLV2LTRC9myb3MCCP9CUoWbEeqhAvXKTScyS3nwBDDVJYuDDbY3YvR4V86T/DnU3qufpaVZ3wQOiJVyBVZ515dYTN+XGq7SuUc3RpfAqVU06jgxaCM0WKV4Df5mGMJWb25e/aFG2Jc7upSqpf3n6aElj+4c/eWr4GdKd0TUIElXBZ0HEN/vNcWzD3F0S4MeVbk1LDakL6HG6oyaSS2gocxYNYxqm9mdMHaXYa4mIYqWqmqBEnbgcHp8H4fgqBxc3Cx8C3otV8IarO5OALaVDA3NaXB1zjLet1587kEpkCNr9OvrYOES2nCl/i4EgbPK01nlXo+Wwm5jsZU5nEG4/Z0bErzqC5TKwOsqpJ7afL2sPWI0IGrXhXL+QCumWCS5iUtwybSkL7CYSk9GC+iY+ev6FAmC4V5JEc4OaWOc9+m/29LniN/iPTSxtUQSZT94pUa3/irIIdH7ReAS3cpeM6OTvumR1PwNxXx3XM1mEGc="
		toolRespSig = "tool-response-signature-9372-1234567890"
		detachedSig = "detached-after-tool-signature-9372-123456"
	)

	t.Run("nonstream_and_stream_toolCall_functionCall_toolResponse_keeps_bypass", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			stream bool
			parts  string
		}{
			{
				name:   "camelCase_nonstream",
				stream: false,
				parts: `[{"toolCall":{"id":"call_744","toolType":"GOOGLE_SEARCH_WEB","args":{"queries":["latest linux kernel"]}},"thoughtSignature":"` + toolCallSig + `"},` +
					`{"functionCall":{"name":"shell","args":{"cmd":"uname -r"},"id":"call_687"}},` +
					`{"toolResponse":{"id":"call_744","toolType":"GOOGLE_SEARCH_WEB","response":{"results":[]}},"thoughtSignature":"` + toolRespSig + `"}]`,
			},
			{
				name:   "camelCase_stream",
				stream: true,
				parts: `[{"toolCall":{"id":"call_744","toolType":"GOOGLE_SEARCH_WEB","args":{"queries":["latest linux kernel"]}},"thoughtSignature":"` + toolCallSig + `"},` +
					`{"functionCall":{"name":"shell","args":{"cmd":"uname -r"},"id":"call_687"}},` +
					`{"toolResponse":{"id":"call_744","toolType":"GOOGLE_SEARCH_WEB","response":{"results":[]}},"thoughtSignature":"` + toolRespSig + `"}]`,
			},
			{
				name:   "snake_case_nonstream",
				stream: false,
				parts: `[{"tool_call":{"id":"call_744","tool_type":"GOOGLE_SEARCH_WEB","args":{"queries":["latest linux kernel"]}},"thought_signature":"` + toolCallSig + `"},` +
					`{"function_call":{"name":"shell","args":{"cmd":"uname -r"},"id":"call_687"}},` +
					`{"tool_response":{"id":"call_744","tool_type":"GOOGLE_SEARCH_WEB","response":{"results":[]}},"thought_signature":"` + toolRespSig + `"}]`,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				internalcache.ClearAntigravityReasoningReplayCache()
				t.Cleanup(internalcache.ClearAntigravityReasoningReplayCache)

				ctx := context.Background()
				opts := cliproxyexecutor.Options{
					SourceFormat:   sdktranslator.FormatOpenAIResponse,
					ResponseFormat: sdktranslator.FormatOpenAIResponse,
				}
				turn1Doc := ojson.NewDocString(`{"session_id":"sess-9372-` + tc.name + `","contents":[{"role":"user","parts":[{"text":"search and run uname"}]}]}`)
				turn1Req := cliproxyexecutor.Request{Model: "gemini-4-neon", Payload: turn1Doc.Bytes()}

				scope, replayReqPayload, _, errPrep1 := prepareGeminiTopLevelReasoningReplayPayloadDoc(ctx, "gemini-4-neon", turn1Req, opts, turn1Doc)
				if errPrep1 != nil {
					t.Fatalf("turn 1 prepare failed: %v", errPrep1)
				}
				if !scope.valid() {
					t.Fatal("expected valid replay scope for gemini-4-neon OpenAI Responses")
				}

				responseBody := []byte(`{"candidates":[{"content":{"role":"model","parts":` + tc.parts + `},"finishReason":"STOP"}]}`)
				if tc.stream {
					acc := newAntigravityReasoningReplayAccumulator(scope, replayReqPayload)
					if acc == nil {
						t.Fatal("expected non-nil accumulator")
					}
					acc.ObserveSSELine(append([]byte("data: "), responseBody...))
					if !acc.Commit(ctx) {
						t.Fatal("expected stream accumulator commit to succeed")
					}
				} else {
					cacheAntigravityReasoningReplayFromResponse(ctx, scope, replayReqPayload, responseBody)
				}

				turn2Doc := ojson.NewDocString(`{
					"session_id":"sess-9372-` + tc.name + `",
					"contents":[
						{"role":"user","parts":[{"text":"search and run uname"}]},
						{"role":"model","parts":[{"functionCall":{"name":"shell","args":{"cmd":"uname -r"},"id":"call_687"},"thoughtSignature":"` + internalsignature.GeminiSkipThoughtSignatureValidator + `"}]},
						{"role":"user","parts":[{"functionResponse":{"name":"shell","id":"call_687","response":{"result":"6.8.0"}}}]}
					]
				}`)
				turn2Req := cliproxyexecutor.Request{Model: "gemini-4-neon", Payload: turn2Doc.Bytes()}
				if _, _, _, errPrep2 := prepareGeminiTopLevelReasoningReplayPayloadDoc(ctx, "gemini-4-neon", turn2Req, opts, turn2Doc); errPrep2 != nil {
					t.Fatalf("turn 2 prepare failed: %v", errPrep2)
				}

				gotSig := turn2Doc.Get("contents.1.parts.0.thoughtSignature").String()
				if gotSig != internalsignature.GeminiSkipThoughtSignatureValidator {
					t.Fatalf("replayed functionCall thoughtSignature = %q, want bypass %q (must not bind toolCall/toolResponse signature)", gotSig, internalsignature.GeminiSkipThoughtSignatureValidator)
				}
			})
		}
	})

	t.Run("toolResponse_after_unsigned_functionCall_does_not_attach_signature", func(t *testing.T) {
		internalcache.ClearAntigravityReasoningReplayCache()
		t.Cleanup(internalcache.ClearAntigravityReasoningReplayCache)

		reqPayload := []byte(`{"sessionId":"sess-9372-after-fc","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		scope := antigravityReasoningReplayScope{modelName: "gemini-4-neon", sessionKey: "session:sess-9372-after-fc"}
		acc := newAntigravityReasoningReplayAccumulator(scope, reqPayload)
		acc.observeResponsePayload([]byte(`{"candidates":[{"content":{"role":"model","parts":[
			{"functionCall":{"name":"shell","args":{"cmd":"uname -r"},"id":"call_687"}},
			{"toolResponse":{"id":"call_744","toolType":"GOOGLE_SEARCH_WEB","response":{"results":[]}},"thoughtSignature":"` + toolRespSig + `"}
		]},"finishReason":"STOP"}]}`))
		if !acc.Commit(context.Background()) {
			t.Fatal("expected commit to succeed")
		}

		items, ok := internalcache.GetAntigravityReasoningReplayItems("gemini-4-neon", "session:sess-9372-after-fc")
		if !ok || len(items) != 1 {
			t.Fatalf("cached items = %d ok=%v, want 1 function_call_part", len(items), ok)
		}
		if got := ojson.GetBytes(items[0], "thoughtSignature").String(); got != "" {
			t.Fatalf("function_call_part captured toolResponse signature %q, want empty", got)
		}
	})

	t.Run("toolCall_does_not_bind_to_preceding_text_or_allow_detached_signature_to_bind_functionCall", func(t *testing.T) {
		internalcache.ClearAntigravityReasoningReplayCache()
		t.Cleanup(internalcache.ClearAntigravityReasoningReplayCache)

		reqPayload := []byte(`{"sessionId":"sess-9372-boundary","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		scope := antigravityReasoningReplayScope{modelName: "gemini-4-neon", sessionKey: "session:sess-9372-boundary"}
		acc := newAntigravityReasoningReplayAccumulator(scope, reqPayload)
		acc.observeResponsePayload([]byte(`{"candidates":[{"content":{"role":"model","parts":[
			{"text":"checking"},
			{"toolCall":{"id":"call_744","toolType":"GOOGLE_SEARCH_WEB","args":{"queries":["q"]}},"thoughtSignature":"` + toolCallSig + `"},
			{"text":"","thoughtSignature":"` + detachedSig + `"},
			{"functionCall":{"name":"shell","args":{"cmd":"uname -r"},"id":"call_687"}}
		]},"finishReason":"STOP"}]}`))
		if !acc.Commit(context.Background()) {
			t.Fatal("expected commit to succeed")
		}

		items, ok := internalcache.GetAntigravityReasoningReplayItems("gemini-4-neon", "session:sess-9372-boundary")
		if !ok {
			t.Fatal("expected cached items")
		}
		for _, item := range items {
			sig := ojson.GetBytes(item, "thoughtSignature").String()
			if sig == toolCallSig || sig == detachedSig {
				t.Fatalf("server-side tool or post-tool detached signature leaked into replay item: %s", item)
			}
		}
	})

	t.Run("request_extraction_and_fingerprint_skip_server_side_tool_parts", func(t *testing.T) {
		reqWithToolParts := []byte(`{"request":{"contents":[
			{"role":"user","parts":[{"text":"hi"}]},
			{"role":"model","parts":[
				{"text":"before"},
				{"toolCall":{"id":"call_744","toolType":"GOOGLE_SEARCH_WEB","args":{}},"thoughtSignature":"` + toolCallSig + `"},
				{"toolResponse":{"id":"call_744","toolType":"GOOGLE_SEARCH_WEB","response":{}},"thoughtSignature":"` + toolRespSig + `"}
			]}
		]}}`)
		items := antigravityReasoningReplayItemsFromRequest(reqWithToolParts)
		if len(items) != 0 {
			t.Fatalf("expected 0 replay items extracted from server-side tool signatures, got %d: %q", len(items), items)
		}

		for _, raw := range []string{
			`{"toolCall":{"id":"1"},"text":"ignored"}`,
			`{"tool_call":{"id":"1"},"text":"ignored"}`,
			`{"toolResponse":{"id":"1"},"text":"ignored"}`,
			`{"tool_response":{"id":"1"},"text":"ignored"}`,
		} {
			if kind, hash := antigravityReplayPartFingerprint(ojson.Parse(raw)); kind != "" || hash != "" {
				t.Fatalf("antigravityReplayPartFingerprint(%s) = (%q, %q), want empty", raw, kind, hash)
			}
		}
		if kind, hash := antigravityReplayPartFingerprint(ojson.Parse(`{"text":"hello","toolCall":null,"toolResponse":null}`)); kind != "text" || hash == "" {
			t.Fatalf("expected text fingerprint when server-side tool keys are null, got (%q, %q)", kind, hash)
		}
	})

	t.Run("thought_signature_before_toolCall_does_not_bind_to_following_functionCall", func(t *testing.T) {
		internalcache.ClearAntigravityReasoningReplayCache()
		t.Cleanup(internalcache.ClearAntigravityReasoningReplayCache)

		const thoughtSig = "thought-before-toolcall-sig-9372-123456"
		reqPayload := []byte(`{"sessionId":"sess-9372-thought-boundary","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		scope := antigravityReasoningReplayScope{modelName: "gemini-4-neon", sessionKey: "session:sess-9372-thought-boundary"}
		acc := newAntigravityReasoningReplayAccumulator(scope, reqPayload)
		acc.observeResponsePayload([]byte(`{"candidates":[{"content":{"role":"model","parts":[
			{"thought":true,"text":"planning","thoughtSignature":"` + thoughtSig + `"},
			{"toolCall":{"id":"call_744","toolType":"GOOGLE_SEARCH_WEB","args":{"queries":["q"]}},"thoughtSignature":"` + toolCallSig + `"},
			{"functionCall":{"name":"shell","args":{"cmd":"uname -r"},"id":"call_687"}}
		]},"finishReason":"STOP"}]}`))
		if !acc.Commit(context.Background()) {
			t.Fatal("expected commit to succeed")
		}

		items, ok := internalcache.GetAntigravityReasoningReplayItems("gemini-4-neon", "session:sess-9372-thought-boundary")
		if !ok || len(items) != 2 {
			t.Fatalf("cached items = %d ok=%v, want 2 (thought_signature + unsigned function_call_part)", len(items), ok)
		}
		for _, item := range items {
			if ojson.GetBytes(item, "type").String() == "function_call_part" {
				if got := ojson.GetBytes(item, "thoughtSignature").String(); got != "" {
					t.Fatalf("function_call_part stole pre-toolCall signature %q, want empty", got)
				}
			}
		}
	})

	t.Run("pending_empty_thought_signature_before_toolCall_does_not_cross_boundary", func(t *testing.T) {
		internalcache.ClearAntigravityReasoningReplayCache()
		t.Cleanup(internalcache.ClearAntigravityReasoningReplayCache)

		const preToolThoughtSig = "empty-thought-before-toolcall-sig-9372-123456"
		reqPayload := []byte(`{"sessionId":"sess-9372-pending-thought","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		scope := antigravityReasoningReplayScope{modelName: "gemini-4-neon", sessionKey: "session:sess-9372-pending-thought"}
		acc := newAntigravityReasoningReplayAccumulator(scope, reqPayload)
		acc.observeResponsePayload([]byte(`{"candidates":[{"content":{"role":"model","parts":[
			{"thought":true,"text":"","thoughtSignature":"` + preToolThoughtSig + `"},
			{"toolCall":{"id":"call_744","toolType":"GOOGLE_SEARCH_WEB","args":{"queries":["q"]}},"thoughtSignature":"` + preToolThoughtSig + `"},
			{"thought":true,"text":"after search"},
			{"functionCall":{"name":"shell","args":{"cmd":"uname -r"},"id":"call_687"}}
		]},"finishReason":"STOP"}]}`))
		if !acc.Commit(context.Background()) {
			t.Fatal("expected commit to succeed")
		}

		items, ok := internalcache.GetAntigravityReasoningReplayItems("gemini-4-neon", "session:sess-9372-pending-thought")
		if !ok || len(items) != 1 {
			t.Fatalf("cached items = %d ok=%v, want 1 unsigned function_call_part; items=%q", len(items), ok, items)
		}
		if got := ojson.GetBytes(items[0], "thoughtSignature").String(); got != "" {
			t.Fatalf("pending pre-tool thought signature leaked across toolCall boundary: %s", items[0])
		}
	})

	t.Run("interleaved_toolResponse_does_not_abort_streaming_partialArgs_functionCall", func(t *testing.T) {
		internalcache.ClearAntigravityReasoningReplayCache()
		t.Cleanup(internalcache.ClearAntigravityReasoningReplayCache)

		reqPayload := []byte(`{"sessionId":"sess-9372-interleaved-fc","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		scope := antigravityReasoningReplayScope{modelName: "gemini-4-neon", sessionKey: "session:sess-9372-interleaved-fc"}
		acc := newAntigravityReasoningReplayAccumulator(scope, reqPayload)
		acc.ObserveSSELine([]byte(`data: {"candidates":[{"index":0,"content":{"role":"model","parts":[{"functionCall":{"id":"call_687","name":"shell","partialArgs":[{"jsonPath":"$.cmd","stringValue":"uname ","willContinue":true}],"willContinue":true}}]}}]}`))
		acc.ObserveSSELine([]byte(`data: {"candidates":[{"index":0,"content":{"role":"model","parts":[{"toolResponse":{"id":"call_744","toolType":"GOOGLE_SEARCH_WEB","response":{"results":[]}},"thoughtSignature":"` + toolRespSig + `"}]}}]}`))
		acc.ObserveSSELine([]byte(`data: {"candidates":[{"index":0,"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.cmd","stringValue":"-r"}],"willContinue":false}}]},"finishReason":"STOP"}]}`))
		if !acc.Commit(context.Background()) {
			t.Fatal("expected Commit to succeed after interleaved toolResponse during streaming partialArgs functionCall")
		}

		items, ok := internalcache.GetAntigravityReasoningReplayItems("gemini-4-neon", "session:sess-9372-interleaved-fc")
		if !ok || len(items) != 1 {
			t.Fatalf("cached items = %d ok=%v, want 1 completed function_call_part", len(items), ok)
		}
		if gotCmd := ojson.GetBytes(items[0], "args.cmd").String(); gotCmd != "uname -r" {
			t.Fatalf("assembled args.cmd = %q, want %q; item=%s", gotCmd, "uname -r", items[0])
		}
		if gotSig := ojson.GetBytes(items[0], "thoughtSignature").String(); gotSig != "" {
			t.Fatalf("streaming function_call_part captured interleaved toolResponse signature %q, want empty", gotSig)
		}
	})

	t.Run("interleaved_detached_then_toolResponse_revokes_inferred_streaming_fc_signature", func(t *testing.T) {
		internalcache.ClearAntigravityReasoningReplayCache()
		t.Cleanup(internalcache.ClearAntigravityReasoningReplayCache)

		reqPayload := []byte(`{"sessionId":"sess-9372-revoke-inferred-fc","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		scope := antigravityReasoningReplayScope{modelName: "gemini-4-neon", sessionKey: "session:sess-9372-revoke-inferred-fc"}
		acc := newAntigravityReasoningReplayAccumulator(scope, reqPayload)
		acc.ObserveSSELine([]byte(`data: {"candidates":[{"index":0,"content":{"role":"model","parts":[{"functionCall":{"id":"call_687","name":"shell","partialArgs":[{"jsonPath":"$.cmd","stringValue":"uname ","willContinue":true}],"willContinue":true}}]}}]}`))
		acc.ObserveSSELine([]byte(`data: {"candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"","thoughtSignature":"` + toolRespSig + `"}]}}]}`))
		acc.ObserveSSELine([]byte(`data: {"candidates":[{"index":0,"content":{"role":"model","parts":[{"toolResponse":{"id":"call_744","toolType":"GOOGLE_SEARCH_WEB","response":{"results":[]}},"thoughtSignature":"` + toolRespSig + `"}]}}]}`))
		acc.ObserveSSELine([]byte(`data: {"candidates":[{"index":0,"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.cmd","stringValue":"-r"}],"willContinue":false}}]},"finishReason":"STOP"}]}`))
		if !acc.Commit(context.Background()) {
			t.Fatal("expected Commit to succeed after revoking inferred toolResponse signature on streaming functionCall")
		}

		items, ok := internalcache.GetAntigravityReasoningReplayItems("gemini-4-neon", "session:sess-9372-revoke-inferred-fc")
		if !ok || len(items) != 1 {
			t.Fatalf("cached items = %d ok=%v, want 1 completed function_call_part", len(items), ok)
		}
		if gotSig := ojson.GetBytes(items[0], "thoughtSignature").String(); gotSig != "" {
			t.Fatalf("streaming function_call_part retained revoked toolResponse signature %q, want empty", gotSig)
		}
	})

	t.Run("dropped_pending_thought_signature_releases_seen_mark_for_post_tool_direct_thought", func(t *testing.T) {
		internalcache.ClearAntigravityReasoningReplayCache()
		t.Cleanup(internalcache.ClearAntigravityReasoningReplayCache)

		const reusableThoughtSig = "reusable-thought-sig-after-toolcall-9372-1234"
		reqPayload := []byte(`{"sessionId":"sess-9372-release-seen","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		scope := antigravityReasoningReplayScope{modelName: "gemini-4-neon", sessionKey: "session:sess-9372-release-seen"}
		acc := newAntigravityReasoningReplayAccumulator(scope, reqPayload)
		acc.observeResponsePayload([]byte(`{"candidates":[{"content":{"role":"model","parts":[
			{"thought":true,"text":"","thoughtSignature":"` + reusableThoughtSig + `"},
			{"toolCall":{"id":"call_744","toolType":"GOOGLE_SEARCH_WEB","args":{"queries":["q"]}},"thoughtSignature":"` + toolCallSig + `"},
			{"thought":true,"text":"after search reasoning","thoughtSignature":"` + reusableThoughtSig + `"}
		]},"finishReason":"STOP"}]}`))
		if !acc.Commit(context.Background()) {
			t.Fatal("expected Commit to succeed")
		}

		items, ok := internalcache.GetAntigravityReasoningReplayItems("gemini-4-neon", "session:sess-9372-release-seen")
		if !ok || len(items) != 1 {
			t.Fatalf("cached items = %d ok=%v, want 1 post-tool thought_signature; items=%q", len(items), ok, items)
		}
		if gotSig := ojson.GetBytes(items[0], "thoughtSignature").String(); gotSig != reusableThoughtSig {
			t.Fatalf("post-tool thoughtSignature = %q, want %q; item=%s", gotSig, reusableThoughtSig, items[0])
		}
		if gotPartIdx := ojson.GetBytes(items[0], "partIndex").Int(); gotPartIdx != 2 {
			t.Fatalf("post-tool thought partIndex = %d, want 2; item=%s", gotPartIdx, items[0])
		}
	})

	t.Run("streaming_fc_continuation_direct_signature_overrides_inferred_before_toolResponse", func(t *testing.T) {
		internalcache.ClearAntigravityReasoningReplayCache()
		t.Cleanup(internalcache.ClearAntigravityReasoningReplayCache)

		const directFCSig = "direct-continuation-fc-sig-9372-123456789"
		reqPayload := []byte(`{"sessionId":"sess-9372-cont-direct-sig","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		scope := antigravityReasoningReplayScope{modelName: "gemini-4-neon", sessionKey: "session:sess-9372-cont-direct-sig"}
		acc := newAntigravityReasoningReplayAccumulator(scope, reqPayload)
		acc.ObserveSSELine([]byte(`data: {"candidates":[{"index":0,"content":{"role":"model","parts":[{"functionCall":{"id":"call_687","name":"shell","partialArgs":[{"jsonPath":"$.cmd","stringValue":"uname ","willContinue":true}],"willContinue":true}}]}}]}`))
		acc.ObserveSSELine([]byte(`data: {"candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"","thoughtSignature":"` + toolRespSig + `"}]}}]}`))
		acc.ObserveSSELine([]byte(`data: {"candidates":[{"index":0,"content":{"role":"model","parts":[{"thoughtSignature":"` + directFCSig + `","functionCall":{"partialArgs":[{"jsonPath":"$.cmd","stringValue":"-a"}],"willContinue":true}}]}}]}`))
		acc.ObserveSSELine([]byte(`data: {"candidates":[{"index":0,"content":{"role":"model","parts":[{"toolResponse":{"id":"call_744","toolType":"GOOGLE_SEARCH_WEB","response":{"results":[]}},"thoughtSignature":"` + toolRespSig + `"}]}}]}`))
		acc.ObserveSSELine([]byte(`data: {"candidates":[{"index":0,"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[],"willContinue":false}}]},"finishReason":"STOP"}]}`))
		if !acc.Commit(context.Background()) {
			t.Fatal("expected Commit to succeed")
		}

		items, ok := internalcache.GetAntigravityReasoningReplayItems("gemini-4-neon", "session:sess-9372-cont-direct-sig")
		if !ok || len(items) != 1 {
			t.Fatalf("cached items = %d ok=%v, want 1 completed function_call_part", len(items), ok)
		}
		if gotSig := ojson.GetBytes(items[0], "thoughtSignature").String(); gotSig != directFCSig {
			t.Fatalf("streaming function_call_part thoughtSignature = %q, want direct continuation signature %q", gotSig, directFCSig)
		}
	})

	t.Run("dropping_pending_thought_preserves_seen_mark_when_signature_already_used_by_functionCall", func(t *testing.T) {
		internalcache.ClearAntigravityReasoningReplayCache()
		t.Cleanup(internalcache.ClearAntigravityReasoningReplayCache)

		const sharedSig = "already-used-by-funcA-sig-9372-1234567890"
		reqPayload := []byte(`{"sessionId":"sess-9372-keep-used-seen","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		scope := antigravityReasoningReplayScope{modelName: "gemini-4-neon", sessionKey: "session:sess-9372-keep-used-seen"}
		acc := newAntigravityReasoningReplayAccumulator(scope, reqPayload)
		acc.observeResponsePayload([]byte(`{"candidates":[{"content":{"role":"model","parts":[
			{"thought":true,"text":"","thoughtSignature":"` + sharedSig + `"},
			{"functionCall":{"name":"tool_a","args":{"x":1},"id":"call_a"},"thoughtSignature":"` + sharedSig + `"},
			{"toolCall":{"id":"call_744","toolType":"GOOGLE_SEARCH_WEB","args":{"queries":["q"]}},"thoughtSignature":"` + toolCallSig + `"},
			{"functionCall":{"name":"tool_b","args":{"y":2},"id":"call_b"}},
			{"text":"","thoughtSignature":"` + sharedSig + `"}
		]},"finishReason":"STOP"}]}`))
		if !acc.Commit(context.Background()) {
			t.Fatal("expected Commit to succeed")
		}

		items, ok := internalcache.GetAntigravityReasoningReplayItems("gemini-4-neon", "session:sess-9372-keep-used-seen")
		if !ok || len(items) != 2 {
			t.Fatalf("cached items = %d ok=%v, want 2 function_call_parts; items=%q", len(items), ok, items)
		}
		if gotA := ojson.GetBytes(items[0], "thoughtSignature").String(); gotA != sharedSig {
			t.Fatalf("tool_a thoughtSignature = %q, want %q", gotA, sharedSig)
		}
		if gotB := ojson.GetBytes(items[1], "thoughtSignature").String(); gotB != "" {
			t.Fatalf("tool_b erroneously reused tool_a signature %q, want empty; item=%s", gotB, items[1])
		}
	})

	t.Run("clean_eof_observes_server_side_tool_output", func(t *testing.T) {
		reqPayload := []byte(`{"sessionId":"sess-9372-eof","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		scope := antigravityReasoningReplayScope{modelName: "gemini-4-neon", sessionKey: "session:sess-9372-eof"}
		acc := newAntigravityReasoningReplayAccumulator(scope, reqPayload)
		acc.observeResponsePayload([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"toolCall":{"id":"call_744","toolType":"GOOGLE_SEARCH_WEB","args":{}},"thoughtSignature":"` + toolCallSig + `"}]}}]}`))
		acc.MarkCleanEOF()
		if !acc.terminal {
			t.Fatal("expected MarkCleanEOF to mark accumulator terminal after observing server-side tool part")
		}
	})
}

func TestClearAntigravityReasoningReplayOnInvalidSignature_ToolTypeMismatch(t *testing.T) {
	internalcache.ClearAntigravityReasoningReplayCache()
	t.Cleanup(internalcache.ClearAntigravityReasoningReplayCache)

	ctx := context.Background()
	modelName := "gemini-4-neon"
	sessionKey := "session:sess-9372-clear"
	items := [][]byte{[]byte(`{"type":"function_call_part","contentIndex":1,"partIndex":0,"name":"shell","call_id":"call_687","args":{"cmd":"uname -r"},"thoughtSignature":"bad-sig"}`)}
	if !internalcache.CacheAntigravityReasoningReplayItems(modelName, sessionKey, items) {
		t.Fatal("expected CacheAntigravityReasoningReplayItems to succeed")
	}
	_, snapshot, ok, errGet := internalcache.GetAntigravityReasoningReplayItemsWithSnapshotRequired(ctx, modelName, sessionKey)
	if errGet != nil || !ok {
		t.Fatalf("expected cached replay item before clear, ok=%v err=%v", ok, errGet)
	}
	scope := antigravityReasoningReplayScope{
		modelName:     modelName,
		sessionKey:    sessionKey,
		cacheSnapshot: snapshot,
	}

	unrelatedBody := []byte(`{"error":{"code":400,"message":"Invalid value at 'generation_config.temperature'","status":"INVALID_ARGUMENT"}}`)
	if errClear := clearAntigravityReasoningReplayOnInvalidSignature(ctx, scope, http.StatusBadRequest, unrelatedBody); errClear != nil {
		t.Fatalf("clearAntigravityReasoningReplayOnInvalidSignature(unrelated) error: %v", errClear)
	}
	if _, stillPresent := internalcache.GetAntigravityReasoningReplayItems(modelName, sessionKey); !stillPresent {
		t.Fatal("unrelated 400 must not clear cached replay entry")
	}

	mismatchBody := []byte(`{"error":{"code":400,"message":"contents[1].parts[0]: Tool type of function_call part does not match with tool call context.","status":"INVALID_ARGUMENT"}}`)
	if errClear := clearAntigravityReasoningReplayOnInvalidSignature(ctx, scope, http.StatusBadRequest, mismatchBody); errClear != nil {
		t.Fatalf("clearAntigravityReasoningReplayOnInvalidSignature(mismatch) error: %v", errClear)
	}
	if _, stillPresent := internalcache.GetAntigravityReasoningReplayItems(modelName, sessionKey); stillPresent {
		t.Fatal("tool type mismatch 400 must clear poisoned cached replay entry")
	}
}
