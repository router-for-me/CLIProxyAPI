package executor

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	internalcache "github.com/router-for-me/CLIProxyAPI/v8/internal/cache"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type reviewGeminiReplayTransport func(*http.Request) (*http.Response, error)

func (f reviewGeminiReplayTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestGeminiCompactionReviewReadOnlyReplay(t *testing.T) {
	testGeminiCompactionReadOnlyReplay(t, geminiCompactionReplayFixture{identity: "header"})
}

type geminiCompactionReplayFixture struct {
	identity string
	shape    string
	stream   bool
}

func TestGeminiCompactionReplaySessionFallback(t *testing.T) {
	for _, tc := range []struct {
		name    string
		fixture geminiCompactionReplayFixture
	}{
		{"headerless", geminiCompactionReplayFixture{}},
		{"headerless_stream", geminiCompactionReplayFixture{stream: true}},
		{"body_session", geminiCompactionReplayFixture{identity: "body"}},
		{"body_metadata_session", geminiCompactionReplayFixture{identity: "body_metadata"}},
		{"canonical_metadata", geminiCompactionReplayFixture{identity: "canonical"}},
		{"execution_metadata", geminiCompactionReplayFixture{identity: "execution"}},
		{"string_input", geminiCompactionReplayFixture{shape: "string"}},
		{"original_request", geminiCompactionReplayFixture{shape: "original"}},
		{"plugin_summary_body", geminiCompactionReplayFixture{shape: "plugin"}},
	} {
		t.Run(tc.name, func(t *testing.T) { testGeminiCompactionReadOnlyReplay(t, tc.fixture) })
	}
}

func testGeminiCompactionReadOnlyReplay(t *testing.T, fixture geminiCompactionReplayFixture) {
	t.Helper()
	for _, tc := range []struct {
		name, reply string
		status      int
		failed      bool
	}{
		{"completed", `{"candidates":[{"content":{"parts":[{"text":"CACHE-884 summary"}]},"finishReason":"STOP"}]}`, 200, false},
		{"aborted", `{"candidates":[{"content":{"parts":[{"text":"partial summary"}]},"finishReason":"UNEXPECTED_TOOL_CALL"}]}`, 200, true},
		{"truncated", `{"candidates":[{"content":{"parts":[{"text":"partial"}]},"finishReason":"MAX_TOKENS"}]}`, 200, true},
		{"unexpected_tool", `{"candidates":[{"content":{"parts":[{"text":"invalid summary"},{"functionCall":{"id":"new-call","name":"exec_command","args":{"cmd":"new"}}}]},"finishReason":"STOP"}]}`, 200, true},
		{"invalid_signature", `{"error":{"message":"Invalid thought signature"}}`, 400, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			internalcache.ClearAntigravityReasoningReplayCache()
			t.Cleanup(internalcache.ClearAntigravityReasoningReplayCache)
			const model = "gemini-3.8-flash"
			const tools = `[{"type":"function","name":"exec_command","parameters":{"type":"object","properties":{"cmd":{"type":"string"}}}}]`
			const user = `{"role":"user","content":"CACHE-884"}`
			signature := testNativeGemini3ThoughtSignature()
			var calls int
			var firstBody []byte
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(reviewGeminiReplayTransport(func(r *http.Request) (*http.Response, error) {
				body, errRead := io.ReadAll(r.Body)
				if errRead != nil {
					return nil, errRead
				}
				calls++
				reply, status := tc.reply, tc.status
				if calls == 1 {
					firstBody = bytes.Clone(body)
					reply = fmt.Sprintf(`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"review-call","name":"exec_command","args":{"cmd":"echo CACHE-884"}},"thoughtSignature":%q}]},"finishReason":"STOP"}]}`, signature)
					status = 200
				} else {
					var found bool
					for _, content := range ojson.GetBytes(body, "contents").Array() {
						for _, part := range content.Get("parts").Array() {
							if part.Get("functionCall").Exists() {
								found = true
								if part.Get("thoughtSignature").String() != signature {
									t.Error("compaction did not restore the cache-only tool signature")
								}
							}
						}
					}
					if !found {
						t.Error("compaction lost the historical tool call")
					}
					if ojson.GetBytes(body, "toolConfig.functionCallingConfig.mode").String() != "NONE" {
						t.Error("summary tools are enabled")
					}
				}
				return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(reply)), Request: r}, nil
			})))
			opts := coreexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse, ResponseFormat: sdktranslator.FormatOpenAIResponse, Metadata: map[string]any{coreexecutor.CallerScopeMetadataKey: t.Name()}}
			switch fixture.identity {
			case "header":
				opts.Headers = http.Header{"Session-Id": {t.Name()}}
			case "canonical":
				opts.Metadata[coreexecutor.CanonicalSessionIDMetadataKey] = "session:" + t.Name()
			case "execution":
				opts.Metadata[coreexecutor.ExecutionSessionMetadataKey] = t.Name()
			}
			withBodyIdentity := func(payload []byte) []byte {
				if fixture.identity != "body" && fixture.identity != "body_metadata" {
					return payload
				}
				doc := ojson.NewDoc(payload)
				path := "session_id"
				if fixture.identity == "body_metadata" {
					path = "metadata.session_id"
				}
				if errSet := doc.Set(path, t.Name()); errSet != nil {
					t.Fatal(errSet)
				}
				return doc.Bytes()
			}
			request := coreexecutor.Request{Model: model, Payload: []byte(fmt.Sprintf(`{"model":%q,"instructions":"Review cache fixture","tools":%s,"input":[%s]}`, model, tools, user))}
			if fixture.shape == "string" {
				doc := ojson.NewDoc(request.Payload)
				if errSet := doc.Set("input", "CACHE-884"); errSet != nil {
					t.Fatal(errSet)
				}
				request.Payload = doc.Bytes()
			}
			request.Payload = withBodyIdentity(request.Payload)
			ctx = helps.EnsureSessionContext(ctx, opts, request.Payload)
			key := antigravityReasoningReplayClientSessionKey(ctx, request, opts)
			if (key != "") != (fixture.identity != "") {
				t.Fatal("fixture session identity does not match the intended replay path")
			}

			auth := &coreauth.Auth{ID: t.Name(), Provider: "gemini", Attributes: map[string]string{"base_url": "https://gemini.example", "api_key": "fixture-key"}}
			exec := NewGeminiExecutor(&config.Config{})
			response, errNormal := exec.Execute(ctx, auth, request, opts)
			if errNormal != nil {
				t.Fatal(errNormal)
			}
			var function string
			var callID string
			for _, item := range ojson.GetBytes(response.Payload, "output").Array() {
				if item.Get("type").String() == "function_call" {
					function = item.Raw
					callID = item.Get("call_id").String()
				}
			}
			if function == "" {
				t.Fatal("fixture function call not returned")
			}
			wrapped, ok := antigravityReplayRequestEnvelopeFromDoc(ojson.NewDoc(firstBody))
			if !ok {
				t.Fatal("native replay envelope missing")
			}
			scope := antigravityReasoningReplayScopeFromRequestDoc(ctx, model, request, opts, ojson.NewDoc(wrapped))
			items, before, found, errPeek := internalcache.PeekAntigravityReasoningReplayItemsWithSnapshotRequired(ctx, scope.modelName, scope.sessionKey)
			if errPeek != nil || !found || len(items) == 0 {
				t.Fatalf("normal Gemini call did not populate replay cache: %v, key %s", errPeek, scope.sessionKey)
			}
			var compactionHash bool
			for _, item := range items {
				compactionHash = compactionHash || ojson.GetBytes(item, "compactionContextHash").String() != ""
			}
			if !compactionHash {
				t.Error("normal Gemini call did not record a compaction-compatible context hash")
			}
			// Deliberately omit every client reasoning carrier: replay must use the ledger.
			request.Payload = []byte(fmt.Sprintf(`{"model":%q,"instructions":"Review cache fixture","tools":%s,"input":[%s,%s,{"type":"function_call_output","call_id":%q,"output":"CACHE-884"},{"type":"compaction_trigger"}]}`, model, tools, user, function, callID))
			request.Payload = withBodyIdentity(request.Payload)
			if fixture.shape == "original" {
				opts.OriginalRequest = bytes.Clone(request.Payload)
				request.Payload = []byte(fmt.Sprintf(`{"model":%q,"input":[{"role":"user","content":"working copy"}]}`, model))
			}
			if fixture.shape == "plugin" {
				opts.CompactionHooks = &coreexecutor.CompactionHooks{Compact: func(_ context.Context, req coreexecutor.CompactionHookRequest) coreexecutor.CompactionHookResponse {
					doc := ojson.NewDoc(req.Body)
					var input []string
					for _, item := range doc.Get("input").Array() {
						if item.Get("type").String() != "compaction_trigger" {
							input = append(input, item.Raw)
						}
					}
					input = append(input, `{"role":"user","content":"Create a checkpoint from this history."}`)
					if errSet := doc.SetRaw("input", "["+strings.Join(input, ",")+"]"); errSet != nil {
						t.Fatal(errSet)
					}
					return coreexecutor.CompactionHookResponse{Handled: true, SummaryBody: doc.Bytes()}
				}}
			}
			var errCompact error
			var compacted []byte
			if fixture.stream {
				result, errStream := exec.ExecuteStream(ctx, auth, request, opts)
				errCompact = errStream
				if errStream == nil {
					completed := 0
					for chunk := range result.Chunks {
						if chunk.Err != nil {
							t.Fatal(chunk.Err)
						}
						for _, line := range bytes.Split(chunk.Payload, []byte("\n")) {
							if !bytes.HasPrefix(line, []byte("data: ")) {
								continue
							}
							frame := bytes.TrimPrefix(line, []byte("data: "))
							if ojson.GetBytes(frame, "type").String() == "response.completed" {
								completed++
								compacted = []byte(ojson.GetBytes(frame, "response").Raw)
							}
						}
					}
					if completed != 1 {
						t.Errorf("completed compaction events=%d, want one", completed)
					}
				} else if result != nil {
					t.Error("failed summary returned a compaction stream")
				}
			} else {
				result, errExecute := exec.Execute(ctx, auth, request, opts)
				errCompact, compacted = errExecute, result.Payload
			}
			if !tc.failed && errCompact == nil {
				output := ojson.GetBytes(compacted, "output").Array()
				if len(output) != 1 || output[0].Get("type").String() != "compaction" {
					t.Error("successful summary did not return exactly one compaction item")
				}
			}

			if (errCompact != nil) != tc.failed {
				t.Errorf("compaction error=%v, want failure=%t", errCompact, tc.failed)
			}
			_, after, _, errAfter := internalcache.PeekAntigravityReasoningReplayItemsWithSnapshotRequired(ctx, scope.modelName, scope.sessionKey)
			if errAfter != nil || !reflect.DeepEqual(before, after) {
				t.Error("compaction changed or invalidated the live replay ledger")
			}
			if calls != 2 {
				t.Errorf("upstream calls=%d, want two", calls)
			}
		})
	}
}
