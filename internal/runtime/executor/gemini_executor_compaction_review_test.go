package executor_test

import (
	"context"
	cryptorand "crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

type compactionReviewUsageSink struct {
	authID string
	items  chan usage.Record
}

func (s *compactionReviewUsageSink) HandleUsage(_ context.Context, record usage.Record) {
	if record.AuthID == s.authID || record.AuthID == s.authID+"-barrier" {
		s.items <- record
	}
}

type compactionReviewNoopSink struct{}

func (compactionReviewNoopSink) HandleUsage(context.Context, usage.Record) {}

type compactionReviewNonceFailure struct{ io.Reader }

func (r compactionReviewNonceFailure) Read(p []byte) (int, error) {
	if len(p) == 12 {
		return 0, io.ErrUnexpectedEOF
	}
	return r.Reader.Read(p)
}

func TestGeminiCompactionReviewUsageOutcome(t *testing.T) {
	for _, tc := range []struct {
		name, reply string
		failed      bool
	}{
		{"completed", compactGeminiSummary, false},
		{"unexpected_tool_call", `{"candidates":[{"content":{"parts":[{"text":"partial visible summary"}]},"finishReason":"UNEXPECTED_TOOL_CALL"}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":6,"totalTokenCount":18,"cachedContentTokenCount":4,"thoughtsTokenCount":2}}`, true},
		{"other", `{"candidates":[{"content":{"parts":[{"text":"partial visible summary"}]},"finishReason":"OTHER"}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":6,"totalTokenCount":18,"cachedContentTokenCount":4,"thoughtsTokenCount":2}}`, true},
		{"unknown", `{"candidates":[{"content":{"parts":[{"text":"partial visible summary"}]},"finishReason":"FUTURE_REASON"}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":6,"totalTokenCount":18,"cachedContentTokenCount":4,"thoughtsTokenCount":2}}`, true},
		{"missing", `{"candidates":[{"content":{"parts":[{"text":"partial visible summary"}]}}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":6,"totalTokenCount":18,"cachedContentTokenCount":4,"thoughtsTokenCount":2}}`, true},
		{"unspecified", `{"candidates":[{"content":{"parts":[{"text":"partial visible summary"}]},"finishReason":"FINISH_REASON_UNSPECIFIED"}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":6,"totalTokenCount":18,"cachedContentTokenCount":4,"thoughtsTokenCount":2}}`, true},
		{"search_output", `{"candidates":[{"content":{"parts":[{"text":"summary"}]},"finishReason":"STOP","groundingMetadata":{"webSearchQueries":["synthetic fixture"]}}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":6,"totalTokenCount":18,"cachedContentTokenCount":4,"thoughtsTokenCount":2}}`, true},
		{"seal_failure", compactGeminiSummary, true},
		{"max_tokens", `{"candidates":[{"content":{"parts":[{"text":"partial"}]},"finishReason":"MAX_TOKENS"}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":6,"totalTokenCount":18,"cachedContentTokenCount":4,"thoughtsTokenCount":2}}`, true},
		{"whitespace", `{"candidates":[{"content":{"parts":[{"text":"   "}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":6,"totalTokenCount":18,"cachedContentTokenCount":4,"thoughtsTokenCount":2}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "seal_failure" {
				original := cryptorand.Reader
				cryptorand.Reader = compactionReviewNonceFailure{original}
				defer func() { cryptorand.Reader = original }()
			}
			auth := compactGeminiAuth()
			auth.ID = t.Name()
			sink := &compactionReviewUsageSink{authID: auth.ID, items: make(chan usage.Record, 8)}
			usage.RegisterNamedPlugin(t.Name(), sink)
			t.Cleanup(func() { usage.RegisterNamedPlugin(t.Name(), compactionReviewNoopSink{}) })
			ctx := compactGeminiContext(func(r *http.Request) (*http.Response, error) { return compactGeminiHTTPResponse(r, 200, tc.reply), nil })
			_, err := executor.NewGeminiExecutor(&config.Config{}).Execute(ctx, auth, cliproxyexecutor.Request{Model: compactGeminiModel, Payload: compactGeminiPayload(`[{"role":"user","content":"summarize"},{"type":"compaction_trigger"}]`)}, compactGeminiOptions())
			if (err != nil) != tc.failed {
				t.Fatalf("compaction error = %v", err)
			}
			usage.PublishRecord(ctx, usage.Record{AuthID: auth.ID + "-barrier", Provider: "test-barrier"})
			deadline := time.NewTimer(5 * time.Second)
			defer deadline.Stop()
			var records []usage.Record
		collect:
			for {
				select {
				case record := <-sink.items:
					if record.AuthID == auth.ID+"-barrier" {
						break collect
					}
					records = append(records, record)
				case <-deadline.C:
					t.Fatal("usage dispatcher did not reach barrier")
				}
			}
			if len(records) != 1 {
				t.Fatalf("usage records = %d, want one", len(records))
			}
			record := records[0]
			if record.Failed != tc.failed {
				t.Errorf("usage failed = %t, want %t", record.Failed, tc.failed)
			}
			if record.Detail.InputTokens != 12 || record.Detail.TotalTokens != 18 || record.Detail.CachedTokens != 4 || record.Detail.ReasoningTokens != 2 {
				t.Errorf("consumed tokens lost: %+v", record.Detail)
			}
			if tc.failed {
				if record.Fail.StatusCode != 502 || record.Fail.Code != usage.FailureRequestScopedCode {
					t.Errorf("failure classification = %+v", record.Fail)
				}
				var scoped interface{ IsRequestScoped() bool }
				if !errors.As(err, &scoped) || !scoped.IsRequestScoped() || !cliproxyauth.IsRequestStopError(err) {
					t.Error("post-generation error must stop without credential feedback")
				}
			}
		})
	}
}

func TestGeminiCompactionReviewHealthyPool(t *testing.T) {
	for _, upstreamFailure := range []bool{false, true} {
		t.Run(fmt.Sprintf("upstream_503=%t", upstreamFailure), func(t *testing.T) {
			manager := cliproxyauth.NewManager(nil, &cliproxyauth.RoundRobinSelector{}, nil)
			manager.SetRetryConfig(0, 0, 2)
			manager.RegisterExecutor(executor.NewGeminiExecutor(&config.Config{}))
			for _, id := range []string{"review-gemini-a", "review-gemini-b"} {
				registry.GetGlobalRegistry().RegisterClient(id, "gemini", []*registry.ModelInfo{{ID: compactGeminiModel}})
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
				auth := compactGeminiAuth()
				auth.ID = id
				if _, err := manager.Register(context.Background(), auth); err != nil {
					t.Fatal(err)
				}
			}
			var calls int
			ctx := compactGeminiContext(func(r *http.Request) (*http.Response, error) {
				calls++
				if upstreamFailure {
					return compactGeminiHTTPResponse(r, 503, `{"error":{"code":503,"message":"fixture unavailable","status":"UNAVAILABLE"}}`), nil
				}
				return compactGeminiHTTPResponse(r, 200, `{"candidates":[{"content":{"parts":[{"text":"partial"}]},"finishReason":"MAX_TOKENS"}]}`), nil
			})
			_, err := manager.Execute(ctx, []string{"gemini"}, cliproxyexecutor.Request{Model: compactGeminiModel, Payload: compactGeminiPayload(`[{"role":"user","content":"summarize"},{"type":"compaction_trigger"}]`)}, compactGeminiOptions())
			wantCalls := 1
			if upstreamFailure {
				wantCalls = 2
			}
			if err == nil || calls != wantCalls {
				t.Errorf("failure error=%v, attempts=%d; want %d", err, calls, wantCalls)
			}
			for _, auth := range manager.List() {
				if got := cliproxyauth.IsAuthAvailableForModel(auth, compactGeminiModel, time.Now()); got == upstreamFailure {
					t.Errorf("credential %s availability=%t, upstream failure=%t", auth.ID, got, upstreamFailure)
				}
			}
		})
	}
}

func TestGeminiCompactionReviewLocalWebsocketMarker(t *testing.T) {
	ctx := cliproxyexecutor.WithLocalWebsocketTurnTracker(compactGeminiContext(func(r *http.Request) (*http.Response, error) {
		return compactGeminiHTTPResponse(r, 200, compactGeminiSummary), nil
	}))
	res, err := executor.NewGeminiExecutor(&config.Config{}).ExecuteStream(ctx, compactGeminiAuth(), cliproxyexecutor.Request{Model: compactGeminiModel, Payload: compactGeminiPayload(`[{"role":"user","content":"summarize"},{"type":"compaction_trigger"}]`)}, compactGeminiOptions())
	if err != nil {
		t.Fatal(err)
	}
	compactGeminiCompleted(t, res.Chunks)
	if !cliproxyexecutor.LocalWebsocketTurnExecuted(ctx) {
		t.Fatal("synthetic compaction did not establish a local websocket boundary")
	}
}

func TestGeminiCompactionReviewHookContext(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			ctx := compactGeminiContext(func(r *http.Request) (*http.Response, error) {
				return compactGeminiHTTPResponse(r, 200, compactGeminiSummary), nil
			})
			check := func(ctx context.Context) {
				if helps.IsGeminiCompactionSummary(ctx) || helps.GeminiCompactionSummaryStateFromContext(ctx) != nil {
					t.Error("public compaction hook inherited active nested summary state")
				}
			}
			opts := compactGeminiOptions()
			opts.CompactionHooks = &cliproxyexecutor.CompactionHooks{
				Compact: func(ctx context.Context, _ cliproxyexecutor.CompactionHookRequest) cliproxyexecutor.CompactionHookResponse {
					check(ctx)
					return cliproxyexecutor.CompactionHookResponse{}
				},
				Seal: func(ctx context.Context, _ cliproxyexecutor.CompactionSealHookRequest) cliproxyexecutor.CompactionSealHookResponse {
					check(ctx)
					return cliproxyexecutor.CompactionSealHookResponse{}
				},
			}
			req := cliproxyexecutor.Request{Model: compactGeminiModel, Payload: compactGeminiPayload(`[{"role":"user","content":"summarize"},{"type":"compaction_trigger"}]`)}
			exec := executor.NewGeminiExecutor(&config.Config{})
			if stream {
				res, err := exec.ExecuteStream(ctx, compactGeminiAuth(), req, opts)
				if err != nil {
					t.Fatal(err)
				}
				compactGeminiCompleted(t, res.Chunks)
			} else {
				if _, err := exec.Execute(ctx, compactGeminiAuth(), req, opts); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
