package pluginhost

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/homeplugins"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestExecutorAdapterCompactionReplayExpandsCapsulesBeforeTranslation(t *testing.T) {
	coreCapsule, errSeal := helps.SealAntigravityCompaction("Summary from core capsule", "chat-model")
	if errSeal != nil {
		t.Fatalf("SealAntigravityCompaction() error = %v", errSeal)
	}

	t.Run("core capsule expanded across Execute ExecuteStream and CountTokens", func(t *testing.T) {
		var seenExecute, seenStream, seenCount []byte
		adapter := newCurrentExecutorAdapterForTest(New(), "chat-replay-plugin", &fakeExecutor{
			identifier: "plugin-chat",
			execute: func(_ context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
				seenExecute = bytes.Clone(req.Payload)
				return pluginapi.ExecutorResponse{
					Payload: []byte(`{"id":"chatcmpl_1","object":"chat.completion","model":"chat-model","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}}`),
				}, nil
			},
			executeStream: func(_ context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
				seenStream = bytes.Clone(req.Payload)
				ch := make(chan pluginapi.ExecutorStreamChunk, 1)
				ch <- pluginapi.ExecutorStreamChunk{
					Payload: []byte(`data: {"id":"chatcmpl_1","object":"chat.completion.chunk","model":"chat-model","choices":[{"index":0,"delta":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`),
				}
				close(ch)
				return pluginapi.ExecutorStreamResponse{Chunks: ch}, nil
			},
			countTokens: func(_ context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
				seenCount = bytes.Clone(req.Payload)
				return pluginapi.ExecutorResponse{
					Payload: []byte(`{"usage":{"prompt_tokens":42}}`),
				}, nil
			},
		}, []sdktranslator.Format{sdktranslator.FormatOpenAI}, []sdktranslator.Format{sdktranslator.FormatOpenAI})

		replayDoc := ojson.NewDocString(`{"model":"chat-model","input":[{"type":"compaction","id":"cmp_ag_compact_1","encrypted_content":""},{"type":"compaction","id":"cmp_foreign_1","encrypted_content":"foreign-opaque"},{"type":"message","role":"user","content":[{"type":"input_text","text":"Continue work"}]}]}`)
		_ = replayDoc.Set("input.0.encrypted_content", coreCapsule)
		payload := replayDoc.Bytes()

		opts := coreexecutor.Options{
			SourceFormat:    sdktranslator.FormatOpenAIResponse,
			ResponseFormat:  sdktranslator.FormatOpenAIResponse,
			OriginalRequest: payload,
		}
		req := coreexecutor.Request{
			Model:   "chat-model",
			Format:  sdktranslator.FormatOpenAIResponse,
			Payload: payload,
		}

		if _, errExec := adapter.Execute(context.Background(), nil, req, opts); errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}
		if !strings.Contains(string(seenExecute), "Summary from core capsule") {
			t.Fatalf("Execute() translated payload missing expanded core capsule: %s", string(seenExecute))
		}
		if strings.Contains(string(seenExecute), "foreign-opaque") {
			t.Fatalf("Execute() translated payload leaked foreign compaction item: %s", string(seenExecute))
		}

		streamOpts := opts
		streamOpts.Stream = true
		streamRes, errStream := adapter.ExecuteStream(context.Background(), nil, req, streamOpts)
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		for range streamRes.Chunks {
		}
		if !strings.Contains(string(seenStream), "Summary from core capsule") {
			t.Fatalf("ExecuteStream() translated payload missing expanded core capsule: %s", string(seenStream))
		}

		if _, errCount := adapter.CountTokens(context.Background(), nil, req, opts); errCount != nil {
			t.Fatalf("CountTokens() error = %v", errCount)
		}
		if !strings.Contains(string(seenCount), "Summary from core capsule") {
			t.Fatalf("CountTokens() translated payload missing expanded core capsule: %s", string(seenCount))
		}
	})

	t.Run("plugin compaction hook expands custom capsule before translation", func(t *testing.T) {
		var seenExecute []byte
		adapter := newCurrentExecutorAdapterForTest(New(), "chat-hook-expand-plugin", &fakeExecutor{
			identifier: "plugin-chat",
			execute: func(_ context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
				seenExecute = bytes.Clone(req.Payload)
				return pluginapi.ExecutorResponse{
					Payload: []byte(`{"id":"chatcmpl_1","object":"chat.completion","model":"chat-model","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`),
				}, nil
			},
		}, []sdktranslator.Format{sdktranslator.FormatOpenAI}, []sdktranslator.Format{sdktranslator.FormatOpenAI})

		payload := []byte(`{"model":"chat-model","input":[{"type":"compaction","id":"cmp_plugin_1","encrypted_content":"plugin-capsule-v1:abc"},{"type":"message","role":"user","content":[{"type":"input_text","text":"Next step"}]}]}`)
		_, errExec := adapter.Execute(context.Background(), nil, coreexecutor.Request{
			Model:   "chat-model",
			Format:  sdktranslator.FormatOpenAIResponse,
			Payload: payload,
		}, coreexecutor.Options{
			SourceFormat:    sdktranslator.FormatOpenAIResponse,
			ResponseFormat:  sdktranslator.FormatOpenAIResponse,
			OriginalRequest: payload,
			CompactionHooks: &coreexecutor.CompactionHooks{
				Expand: func(_ context.Context, req coreexecutor.CompactionExpandHookRequest) coreexecutor.CompactionExpandHookResponse {
					if req.EncryptedContent == "plugin-capsule-v1:abc" {
						return coreexecutor.CompactionExpandHookResponse{
							Handled: true,
							Summary: "Summary from plugin expand hook",
						}
					}
					return coreexecutor.CompactionExpandHookResponse{}
				},
			},
		})
		if errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}
		if !strings.Contains(string(seenExecute), "Summary from plugin expand hook") {
			t.Fatalf("Execute() translated payload missing plugin expanded summary: %s", string(seenExecute))
		}
	})

	t.Run("corrupt core capsule returns bad request without calling plugin", func(t *testing.T) {
		var calls atomic.Int32
		adapter := newCurrentExecutorAdapterForTest(New(), "chat-bad-capsule-plugin", &fakeExecutor{
			identifier: "plugin-chat",
			execute: func(_ context.Context, _ pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
				calls.Add(1)
				return pluginapi.ExecutorResponse{}, nil
			},
		}, []sdktranslator.Format{sdktranslator.FormatOpenAI}, []sdktranslator.Format{sdktranslator.FormatOpenAI})

		payload := []byte(`{"model":"chat-model","input":[{"type":"compaction","id":"cmp_ag_compact_bad","encrypted_content":"cpa-ag-compact-v1:not-valid-base64!!!"}]}`)
		_, errExec := adapter.Execute(context.Background(), nil, coreexecutor.Request{
			Model:   "chat-model",
			Format:  sdktranslator.FormatOpenAIResponse,
			Payload: payload,
		}, coreexecutor.Options{
			SourceFormat:    sdktranslator.FormatOpenAIResponse,
			ResponseFormat:  sdktranslator.FormatOpenAIResponse,
			OriginalRequest: payload,
		})
		if errExec == nil {
			t.Fatal("Execute() error = nil, want bad request error for corrupt capsule")
		}
		if calls.Load() != 0 {
			t.Fatalf("plugin calls = %d, want 0", calls.Load())
		}
		if got := clienterror.HTTPStatusFromError(errExec); got != http.StatusBadRequest {
			t.Fatalf("HTTPStatusFromError() = %d, want %d (err=%v)", got, http.StatusBadRequest, errExec)
		}
	})
}

func TestExecutorAdapterResponsesCompactForChatCompletionsPlugin(t *testing.T) {
	priorCapsule, errSeal := helps.SealAntigravityCompaction("Earlier compacted context", "chat-model")
	if errSeal != nil {
		t.Fatalf("SealAntigravityCompaction() error = %v", errSeal)
	}

	var seenReq pluginapi.ExecutorRequest
	var calls atomic.Int32
	adapter := newCurrentExecutorAdapterForTest(New(), "chat-compact-plugin", &fakeExecutor{
		identifier: "plugin-chat",
		execute: func(_ context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
			calls.Add(1)
			seenReq = req
			return pluginapi.ExecutorResponse{
				Payload: []byte(`{"id":"chatcmpl_sum","object":"chat.completion","model":"chat-model","choices":[{"index":0,"message":{"role":"assistant","content":"Concise summary of conversation."},"finish_reason":"stop"}],"usage":{"prompt_tokens":33,"completion_tokens":11,"total_tokens":44}}`),
				Headers: http.Header{"X-Plugin-Header": []string{"ok"}},
				Attribution: &pluginapi.UsageAttribution{
					AuthType: "oauth",
					Source:   "plugin-chat-account",
				},
			}, nil
		},
	}, []sdktranslator.Format{sdktranslator.FormatOpenAI}, []sdktranslator.Format{sdktranslator.FormatOpenAI})

	doc := ojson.NewDocString(`{"model":"chat-model","input":[{"type":"compaction","id":"cmp_ag_compact_prev","encrypted_content":""},{"type":"message","role":"user","content":[{"type":"input_text","text":"Implement feature X"}]}]}`)
	_ = doc.Set("input.0.encrypted_content", priorCapsule)
	payload := doc.Bytes()

	resp, attribution, errExec := adapter.executeWithAttribution(context.Background(), nil, coreexecutor.Request{
		Model:   "chat-model",
		Format:  sdktranslator.FormatOpenAIResponse,
		Payload: payload,
	}, coreexecutor.Options{
		Alt:             "responses/compact",
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		ResponseFormat:  sdktranslator.FormatOpenAIResponse,
		OriginalRequest: payload,
	})
	if errExec != nil {
		t.Fatalf("executeWithAttribution() error = %v", errExec)
	}
	if calls.Load() != 1 {
		t.Fatalf("plugin calls = %d, want 1", calls.Load())
	}
	if seenReq.Alt != "" {
		t.Fatalf("summary call Alt = %q, want empty", seenReq.Alt)
	}
	if seenReq.Stream {
		t.Fatal("summary call Stream = true, want false")
	}
	if !strings.Contains(string(seenReq.Payload), "Earlier compacted context") {
		t.Fatalf("summary call payload missing expanded prior capsule: %s", string(seenReq.Payload))
	}
	if !strings.Contains(string(seenReq.Payload), helps.DefaultCompactionSummaryPrompt) {
		t.Fatalf("summary call payload missing default compaction summary prompt: %s", string(seenReq.Payload))
	}
	if gotObj := ojson.GetBytesNoCopy(resp.Payload, "object").String(); gotObj != "response.compaction" {
		t.Fatalf("response object = %q, want response.compaction (payload=%s)", gotObj, string(resp.Payload))
	}
	if gotType := ojson.GetBytesNoCopy(resp.Payload, "output.0.type").String(); gotType != "compaction" {
		t.Fatalf("output.0.type = %q, want compaction", gotType)
	}
	capsule := ojson.GetBytesNoCopy(resp.Payload, "output.0.encrypted_content").String()
	unsealed, errUnseal := helps.UnsealAntigravityCompaction(capsule)
	if errUnseal != nil {
		t.Fatalf("UnsealAntigravityCompaction(%q) error = %v", capsule, errUnseal)
	}
	if unsealed != "Concise summary of conversation." {
		t.Fatalf("unsealed summary = %q, want %q", unsealed, "Concise summary of conversation.")
	}
	if gotIn := ojson.GetBytesNoCopy(resp.Payload, "usage.input_tokens").Int(); gotIn != 33 {
		t.Fatalf("usage.input_tokens = %d, want 33", gotIn)
	}
	if gotOut := ojson.GetBytesNoCopy(resp.Payload, "usage.output_tokens").Int(); gotOut != 11 {
		t.Fatalf("usage.output_tokens = %d, want 11", gotOut)
	}
	if resp.Headers.Get("X-Plugin-Header") != "ok" {
		t.Fatalf("X-Plugin-Header = %q, want ok", resp.Headers.Get("X-Plugin-Header"))
	}
	if attribution == nil || attribution.Source != "plugin-chat-account" {
		t.Fatalf("attribution = %+v, want Source=plugin-chat-account", attribution)
	}

	// Streaming /responses/compact must be rejected with 400.
	_, errStream := adapter.ExecuteStream(context.Background(), nil, coreexecutor.Request{
		Model:   "chat-model",
		Format:  sdktranslator.FormatOpenAIResponse,
		Payload: payload,
	}, coreexecutor.Options{
		Alt:             "responses/compact",
		Stream:          true,
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		ResponseFormat:  sdktranslator.FormatOpenAIResponse,
		OriginalRequest: payload,
	})
	if errStream == nil {
		t.Fatal("ExecuteStream(responses/compact) error = nil, want 400 error")
	}
	if got := clienterror.HTTPStatusFromError(errStream); got != http.StatusBadRequest {
		t.Fatalf("ExecuteStream(responses/compact) status = %d, want %d", got, http.StatusBadRequest)
	}
	if calls.Load() != 1 {
		t.Fatalf("plugin calls after rejected stream = %d, want 1", calls.Load())
	}
}

func TestExecutorAdapterCompactionTriggerForChatCompletionsPlugin(t *testing.T) {
	var seenReq pluginapi.ExecutorRequest
	adapter := newCurrentExecutorAdapterForTest(New(), "chat-trigger-plugin", &fakeExecutor{
		identifier: "plugin-chat",
		execute: func(_ context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
			seenReq = req
			return pluginapi.ExecutorResponse{
				Payload: []byte(`{"id":"chatcmpl_trig","object":"chat.completion","model":"chat-model","choices":[{"index":0,"message":{"role":"assistant","content":"Triggered summary text."},"finish_reason":"stop"}],"usage":{"prompt_tokens":20,"completion_tokens":7,"total_tokens":27}}`),
			}, nil
		},
	}, []sdktranslator.Format{sdktranslator.FormatOpenAI}, []sdktranslator.Format{sdktranslator.FormatOpenAI})

	payload := []byte(`{"model":"chat-model","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"Work so far"}]},{"type":"compaction_trigger"}]}`)

	// Non-streaming compaction_trigger.
	resp, errExec := adapter.Execute(context.Background(), nil, coreexecutor.Request{
		Model:   "chat-model",
		Format:  sdktranslator.FormatOpenAIResponse,
		Payload: payload,
	}, coreexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		ResponseFormat:  sdktranslator.FormatOpenAIResponse,
		OriginalRequest: payload,
	})
	if errExec != nil {
		t.Fatalf("Execute(compaction_trigger) error = %v", errExec)
	}
	if strings.Contains(string(seenReq.Payload), "compaction_trigger") {
		t.Fatalf("summary call payload still contains compaction_trigger: %s", string(seenReq.Payload))
	}
	if gotObj := ojson.GetBytesNoCopy(resp.Payload, "object").String(); gotObj != "response.compaction" {
		t.Fatalf("Execute(compaction_trigger) object = %q, want response.compaction", gotObj)
	}

	// Streaming compaction_trigger.
	streamRes, errStream := adapter.ExecuteStream(context.Background(), nil, coreexecutor.Request{
		Model:   "chat-model",
		Format:  sdktranslator.FormatOpenAIResponse,
		Payload: payload,
	}, coreexecutor.Options{
		Stream:          true,
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		ResponseFormat:  sdktranslator.FormatOpenAIResponse,
		OriginalRequest: payload,
	})
	if errStream != nil {
		t.Fatalf("ExecuteStream(compaction_trigger) error = %v", errStream)
	}
	if ct := streamRes.Headers.Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("stream Content-Type = %q, want text/event-stream", ct)
	}
	var all bytes.Buffer
	for chunk := range streamRes.Chunks {
		if chunk.Err != nil {
			t.Fatalf("unexpected stream chunk error: %v", chunk.Err)
		}
		all.Write(chunk.Payload)
	}
	sse := all.String()
	if !strings.Contains(sse, "event: response.completed") || !strings.Contains(sse, `"type":"compaction"`) {
		t.Fatalf("compaction stream missing expected SSE frames: %s", sse)
	}
	if !strings.Contains(sse, "cpa-ag-compact-v1:") {
		t.Fatalf("compaction stream missing sealed capsule: %s", sse)
	}
}

func TestExecutorAdapterCompactionHooksIntegration(t *testing.T) {
	t.Run("prompt override and custom seal", func(t *testing.T) {
		var seenBody []byte
		adapter := newCurrentExecutorAdapterForTest(New(), "chat-hooks-override", &fakeExecutor{
			identifier: "plugin-chat",
			execute: func(_ context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
				seenBody = bytes.Clone(req.Payload)
				return pluginapi.ExecutorResponse{
					Payload: []byte(`{"id":"chatcmpl_1","object":"chat.completion","model":"chat-model","choices":[{"index":0,"message":{"role":"assistant","content":"Custom prompted summary."},"finish_reason":"stop"}],"usage":{"prompt_tokens":15,"completion_tokens":5,"total_tokens":20}}`),
				}, nil
			},
		}, []sdktranslator.Format{sdktranslator.FormatOpenAI}, []sdktranslator.Format{sdktranslator.FormatOpenAI})

		payload := []byte(`{"model":"chat-model","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"Debug issue"}]}]}`)
		resp, errExec := adapter.Execute(context.Background(), nil, coreexecutor.Request{
			Model:   "chat-model",
			Format:  sdktranslator.FormatOpenAIResponse,
			Payload: payload,
		}, coreexecutor.Options{
			Alt:             "responses/compact",
			SourceFormat:    sdktranslator.FormatOpenAIResponse,
			ResponseFormat:  sdktranslator.FormatOpenAIResponse,
			OriginalRequest: payload,
			CompactionHooks: &coreexecutor.CompactionHooks{
				Compact: func(_ context.Context, req coreexecutor.CompactionHookRequest) coreexecutor.CompactionHookResponse {
					if req.Provider != "plugin-provider" || req.Alt != "responses/compact" {
						t.Errorf("unexpected Compact req: %+v", req)
					}
					return coreexecutor.CompactionHookResponse{
						Handled:       true,
						SummaryPrompt: "Custom plugin compaction prompt.",
						Headers:       http.Header{"X-Compaction-Hook": []string{"custom"}},
					}
				},
				Seal: func(_ context.Context, req coreexecutor.CompactionSealHookRequest) coreexecutor.CompactionSealHookResponse {
					if req.Summary != "Custom prompted summary." {
						t.Errorf("Seal summary = %q, want Custom prompted summary.", req.Summary)
					}
					return coreexecutor.CompactionSealHookResponse{
						Handled:          true,
						EncryptedContent: "custom-capsule-v1:sealed",
						ItemID:           "cmp_custom_1",
						ResponseID:       "resp_custom_1",
					}
				},
			},
		})
		if errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}
		if !strings.Contains(string(seenBody), "Custom plugin compaction prompt.") {
			t.Fatalf("summary body did not use overridden prompt: %s", string(seenBody))
		}
		if got := ojson.GetBytesNoCopy(resp.Payload, "id").String(); got != "resp_custom_1" {
			t.Fatalf("response id = %q, want resp_custom_1", got)
		}
		if got := ojson.GetBytesNoCopy(resp.Payload, "output.0.id").String(); got != "cmp_custom_1" {
			t.Fatalf("item id = %q, want cmp_custom_1", got)
		}
		if got := ojson.GetBytesNoCopy(resp.Payload, "output.0.encrypted_content").String(); got != "custom-capsule-v1:sealed" {
			t.Fatalf("encrypted_content = %q, want custom-capsule-v1:sealed", got)
		}
		if resp.Headers.Get("X-Compaction-Hook") != "custom" {
			t.Fatalf("X-Compaction-Hook = %q, want custom", resp.Headers.Get("X-Compaction-Hook"))
		}
	})

	t.Run("takeover and reject bypass plugin executor", func(t *testing.T) {
		var calls atomic.Int32
		adapter := newCurrentExecutorAdapterForTest(New(), "chat-hooks-takeover", &fakeExecutor{
			identifier: "plugin-chat",
			execute: func(_ context.Context, _ pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
				calls.Add(1)
				return pluginapi.ExecutorResponse{}, nil
			},
		}, []sdktranslator.Format{sdktranslator.FormatOpenAI}, []sdktranslator.Format{sdktranslator.FormatOpenAI})

		payload := []byte(`{"model":"chat-model","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"Hi"}]},{"type":"compaction_trigger"}]}`)

		// Takeover on stream path.
		streamRes, errStream := adapter.ExecuteStream(context.Background(), nil, coreexecutor.Request{
			Model:   "chat-model",
			Format:  sdktranslator.FormatOpenAIResponse,
			Payload: payload,
		}, coreexecutor.Options{
			Stream:          true,
			SourceFormat:    sdktranslator.FormatOpenAIResponse,
			ResponseFormat:  sdktranslator.FormatOpenAIResponse,
			OriginalRequest: payload,
			CompactionHooks: &coreexecutor.CompactionHooks{
				Compact: func(_ context.Context, _ coreexecutor.CompactionHookRequest) coreexecutor.CompactionHookResponse {
					return coreexecutor.CompactionHookResponse{
						Handled:          true,
						EncryptedContent: "takeover-capsule-v1:xyz",
						ItemID:           "cmp_takeover_1",
						ResponseID:       "resp_takeover_1",
					}
				},
			},
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream(takeover) error = %v", errStream)
		}
		var buf bytes.Buffer
		for chunk := range streamRes.Chunks {
			buf.Write(chunk.Payload)
		}
		if !strings.Contains(buf.String(), "takeover-capsule-v1:xyz") {
			t.Fatalf("stream takeover missing capsule: %s", buf.String())
		}
		if calls.Load() != 0 {
			t.Fatalf("plugin calls after takeover = %d, want 0", calls.Load())
		}

		// Reject on non-stream path.
		_, errReject := adapter.Execute(context.Background(), nil, coreexecutor.Request{
			Model:   "chat-model",
			Format:  sdktranslator.FormatOpenAIResponse,
			Payload: payload,
		}, coreexecutor.Options{
			Alt:             "responses/compact",
			SourceFormat:    sdktranslator.FormatOpenAIResponse,
			ResponseFormat:  sdktranslator.FormatOpenAIResponse,
			OriginalRequest: payload,
			CompactionHooks: &coreexecutor.CompactionHooks{
				Compact: func(_ context.Context, _ coreexecutor.CompactionHookRequest) coreexecutor.CompactionHookResponse {
					return coreexecutor.CompactionHookResponse{
						Handled:          true,
						Reject:           true,
						RejectStatusCode: http.StatusForbidden,
						RejectMessage:    "compaction denied by policy",
					}
				},
			},
		})
		var hookErr *helps.CompactionHookError
		if !errors.As(errReject, &hookErr) || hookErr.StatusCode() != http.StatusForbidden {
			t.Fatalf("Execute(reject) error = %v, want *helps.CompactionHookError(403)", errReject)
		}
		if calls.Load() != 0 {
			t.Fatalf("plugin calls after reject = %d, want 0", calls.Load())
		}
	})

	t.Run("incomplete summary response fails with bad gateway", func(t *testing.T) {
		adapter := newCurrentExecutorAdapterForTest(New(), "chat-incomplete-summary", &fakeExecutor{
			identifier: "plugin-chat",
			execute: func(_ context.Context, _ pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
				return pluginapi.ExecutorResponse{
					Payload: []byte(`{"id":"chatcmpl_trunc","object":"chat.completion","model":"chat-model","choices":[{"index":0,"message":{"role":"assistant","content":"Partial..."},"finish_reason":"length"}]}`),
				}, nil
			},
		}, []sdktranslator.Format{sdktranslator.FormatOpenAI}, []sdktranslator.Format{sdktranslator.FormatOpenAI})

		payload := []byte(`{"model":"chat-model","input":"Summarize this"}`)
		_, errExec := adapter.Execute(context.Background(), nil, coreexecutor.Request{
			Model:   "chat-model",
			Format:  sdktranslator.FormatOpenAIResponse,
			Payload: payload,
		}, coreexecutor.Options{
			Alt:             "responses/compact",
			SourceFormat:    sdktranslator.FormatOpenAIResponse,
			ResponseFormat:  sdktranslator.FormatOpenAIResponse,
			OriginalRequest: payload,
		})
		if errExec == nil {
			t.Fatal("Execute() error = nil, want bad gateway error for incomplete summary")
		}
		if got := clienterror.HTTPStatusFromError(errExec); got != http.StatusBadGateway {
			t.Fatalf("HTTPStatusFromError() = %d, want %d (err=%v)", got, http.StatusBadGateway, errExec)
		}
	})
}

func TestExecutorAdapterNativeResponsesPluginPreservesPassthroughAndExpandsRecognized(t *testing.T) {
	coreCapsule, errSeal := helps.SealAntigravityCompaction("CPA core summary", "resp-model")
	if errSeal != nil {
		t.Fatalf("SealAntigravityCompaction() error = %v", errSeal)
	}

	var seenReq pluginapi.ExecutorRequest
	adapter := newCurrentExecutorAdapterForTest(New(), "native-responses-plugin", &fakeExecutor{
		identifier: "plugin-responses",
		execute: func(_ context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
			seenReq = req
			return pluginapi.ExecutorResponse{
				Payload: []byte(`{"id":"resp_native_1","object":"response.compaction","output":[{"type":"compaction","id":"cmp_native_1","encrypted_content":"upstream-opaque"}],"usage":{"input_tokens":5,"output_tokens":3,"total_tokens":8}}`),
			}, nil
		},
	}, []sdktranslator.Format{sdktranslator.FormatOpenAIResponse}, []sdktranslator.Format{sdktranslator.FormatOpenAIResponse})

	doc := ojson.NewDocString(`{"model":"resp-model","input":[{"type":"compaction","id":"cmp_ag_compact_1","encrypted_content":""},{"type":"compaction","id":"cmp_upstream_1","encrypted_content":"upstream-foreign"}]}`)
	_ = doc.Set("input.0.encrypted_content", coreCapsule)
	payload := doc.Bytes()

	resp, errExec := adapter.Execute(context.Background(), nil, coreexecutor.Request{
		Model:   "resp-model",
		Format:  sdktranslator.FormatOpenAIResponse,
		Payload: payload,
	}, coreexecutor.Options{
		Alt:             "responses/compact",
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		ResponseFormat:  sdktranslator.FormatOpenAIResponse,
		OriginalRequest: payload,
	})
	if errExec != nil {
		t.Fatalf("Execute() error = %v", errExec)
	}
	if seenReq.Alt != "responses/compact" {
		t.Fatalf("native plugin Alt = %q, want responses/compact", seenReq.Alt)
	}
	if !strings.Contains(string(seenReq.Payload), "CPA core summary") {
		t.Fatalf("native plugin payload missing expanded recognized CPA capsule: %s", string(seenReq.Payload))
	}
	if !strings.Contains(string(seenReq.Payload), "upstream-foreign") {
		t.Fatalf("native plugin payload dropped foreign compaction item: %s", string(seenReq.Payload))
	}
	if got := ojson.GetBytesNoCopy(resp.Payload, "id").String(); got != "resp_native_1" {
		t.Fatalf("native plugin response id = %q, want resp_native_1", got)
	}
}

func TestExecutorAdapterHostCompactionRejectsMissingHistory(t *testing.T) {
	var calls atomic.Int32
	adapter := newCurrentExecutorAdapterForTest(New(), "chat-history-guard", &fakeExecutor{
		identifier: "plugin-chat",
		execute: func(_ context.Context, _ pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
			calls.Add(1)
			return pluginapi.ExecutorResponse{
				Payload: []byte(`{"id":"chatcmpl_1","object":"chat.completion","model":"chat-model","choices":[{"index":0,"message":{"role":"assistant","content":"should not run"},"finish_reason":"stop"}]}`),
			}, nil
		},
	}, []sdktranslator.Format{sdktranslator.FormatOpenAI}, []sdktranslator.Format{sdktranslator.FormatOpenAI})

	t.Run("HTTP previous_response_id with compaction_trigger returns 400", func(t *testing.T) {
		payload := []byte(`{"model":"chat-model","previous_response_id":"resp_prev_1","input":[{"type":"compaction_trigger"}]}`)
		_, errExec := adapter.Execute(context.Background(), nil, coreexecutor.Request{
			Model:   "chat-model",
			Format:  sdktranslator.FormatOpenAIResponse,
			Payload: payload,
		}, coreexecutor.Options{
			SourceFormat:    sdktranslator.FormatOpenAIResponse,
			ResponseFormat:  sdktranslator.FormatOpenAIResponse,
			OriginalRequest: payload,
		})
		if errExec == nil {
			t.Fatal("Execute() error = nil, want 400 error")
		}
		if got := clienterror.HTTPStatusFromError(errExec); got != http.StatusBadRequest {
			t.Fatalf("HTTPStatusFromError() = %d, want %d (err=%v)", got, http.StatusBadRequest, errExec)
		}
		if calls.Load() != 0 {
			t.Fatalf("plugin calls = %d, want 0", calls.Load())
		}
	})

	t.Run("WebSocket previous_response_id with compaction_trigger requests full context", func(t *testing.T) {
		payload := []byte(`{"type":"response.create","event_id":"evt_prev_1","model":"chat-model","previous_response_id":"resp_prev_1","input":[{"type":"compaction_trigger"}]}`)
		wsCtx := coreexecutor.WithDownstreamWebsocket(context.Background())
		_, errStream := adapter.ExecuteStream(wsCtx, nil, coreexecutor.Request{
			Model:   "chat-model",
			Format:  sdktranslator.FormatOpenAIResponse,
			Payload: payload,
		}, coreexecutor.Options{
			Stream:          true,
			SourceFormat:    sdktranslator.FormatOpenAIResponse,
			ResponseFormat:  sdktranslator.FormatOpenAIResponse,
			OriginalRequest: payload,
		})
		var turnErr *coreexecutor.UpstreamWebsocketTurnError
		if !errors.As(errStream, &turnErr) || !turnErr.FullContextRequired || turnErr.EventID != "evt_prev_1" {
			t.Fatalf("ExecuteStream() error = %v, want UpstreamWebsocketTurnError(FullContextRequired=true, EventID=evt_prev_1)", errStream)
		}
		if calls.Load() != 0 {
			t.Fatalf("plugin calls = %d, want 0", calls.Load())
		}
	})

	t.Run("response.append returns 400 over HTTP and full context error over WebSocket", func(t *testing.T) {
		payload := []byte(`{"type":"response.append","event_id":"evt_append_1","model":"chat-model","input":[{"type":"compaction_trigger"}]}`)
		_, errHTTP := adapter.Execute(context.Background(), nil, coreexecutor.Request{
			Model:   "chat-model",
			Format:  sdktranslator.FormatOpenAIResponse,
			Payload: payload,
		}, coreexecutor.Options{
			SourceFormat:    sdktranslator.FormatOpenAIResponse,
			ResponseFormat:  sdktranslator.FormatOpenAIResponse,
			OriginalRequest: payload,
		})
		if got := clienterror.HTTPStatusFromError(errHTTP); got != http.StatusBadRequest {
			t.Fatalf("HTTP response.append status = %d, want %d (err=%v)", got, http.StatusBadRequest, errHTTP)
		}

		wsCtx := coreexecutor.WithDownstreamWebsocket(context.Background())
		_, errWS := adapter.ExecuteStream(wsCtx, nil, coreexecutor.Request{
			Model:   "chat-model",
			Format:  sdktranslator.FormatOpenAIResponse,
			Payload: payload,
		}, coreexecutor.Options{
			Stream:          true,
			SourceFormat:    sdktranslator.FormatOpenAIResponse,
			ResponseFormat:  sdktranslator.FormatOpenAIResponse,
			OriginalRequest: payload,
		})
		var turnErr *coreexecutor.UpstreamWebsocketTurnError
		if !errors.As(errWS, &turnErr) || !turnErr.FullContextRequired || turnErr.EventID != "evt_append_1" {
			t.Fatalf("WS response.append error = %v, want UpstreamWebsocketTurnError(FullContextRequired=true, EventID=evt_append_1)", errWS)
		}
		if calls.Load() != 0 {
			t.Fatalf("plugin calls = %d, want 0", calls.Load())
		}
	})

	t.Run("empty conversation input with only compaction_trigger returns 400", func(t *testing.T) {
		payload := []byte(`{"model":"chat-model","input":[{"type":"compaction_trigger"}]}`)
		_, errExec := adapter.Execute(context.Background(), nil, coreexecutor.Request{
			Model:   "chat-model",
			Format:  sdktranslator.FormatOpenAIResponse,
			Payload: payload,
		}, coreexecutor.Options{
			SourceFormat:    sdktranslator.FormatOpenAIResponse,
			ResponseFormat:  sdktranslator.FormatOpenAIResponse,
			OriginalRequest: payload,
		})
		if got := clienterror.HTTPStatusFromError(errExec); got != http.StatusBadRequest {
			t.Fatalf("empty input status = %d, want %d (err=%v)", got, http.StatusBadRequest, errExec)
		}
		if calls.Load() != 0 {
			t.Fatalf("plugin calls = %d, want 0", calls.Load())
		}
	})
}

func TestExecutorAdapterHostCompactionValidatesHomeLocalGrantBeforeHooks(t *testing.T) {
	host := New()
	loaded := &loadedPlugin{
		configYAML: []byte("enabled: true\n"),
	}
	host.mu.Lock()
	host.loaded["home-local-compact-plugin"] = loaded
	host.mu.Unlock()

	var pluginCalls, expandCalls, compactCalls atomic.Int32
	adapter := newCurrentExecutorAdapterForTest(host, "home-local-compact-plugin", &fakeExecutor{
		identifier: "plugin-chat",
		execute: func(_ context.Context, _ pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
			pluginCalls.Add(1)
			return pluginapi.ExecutorResponse{}, nil
		},
	}, []sdktranslator.Format{sdktranslator.FormatOpenAI}, []sdktranslator.Format{sdktranslator.FormatOpenAI})
	adapter.homePlugin = loaded

	grantCtx := homeplugins.WithLocalExecutorGrant(context.Background(), homeplugins.LocalExecutorGrant{
		Plugin:       "home-local-compact-plugin",
		Version:      adapter.version,
		ConfigDigest: "stale-config-digest",
		Model:        "chat-model",
		Valid:        func() bool { return true },
	})

	payload := []byte(`{"model":"chat-model","input":[{"type":"compaction","id":"cmp_plugin_1","encrypted_content":"plugin-capsule-v1:abc"},{"type":"message","role":"user","content":[{"type":"input_text","text":"Hi"}]},{"type":"compaction_trigger"}]}`)
	hooks := &coreexecutor.CompactionHooks{
		Expand: func(_ context.Context, _ coreexecutor.CompactionExpandHookRequest) coreexecutor.CompactionExpandHookResponse {
			expandCalls.Add(1)
			return coreexecutor.CompactionExpandHookResponse{Handled: true, Summary: "expanded"}
		},
		Compact: func(_ context.Context, _ coreexecutor.CompactionHookRequest) coreexecutor.CompactionHookResponse {
			compactCalls.Add(1)
			return coreexecutor.CompactionHookResponse{
				Handled:          true,
				EncryptedContent: "takeover-capsule-v1:should-not-run",
			}
		},
	}

	_, errExec := adapter.Execute(grantCtx, nil, coreexecutor.Request{
		Model:   "chat-model",
		Format:  sdktranslator.FormatOpenAIResponse,
		Payload: payload,
	}, coreexecutor.Options{
		Alt:             "responses/compact",
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		ResponseFormat:  sdktranslator.FormatOpenAIResponse,
		OriginalRequest: payload,
		CompactionHooks: hooks,
	})
	var authErr *coreauth.Error
	if !errors.As(errExec, &authErr) || authErr.Code != coreauth.ErrorCodeHomeExecutorPluginUnavailable || authErr.HTTPStatus != http.StatusServiceUnavailable {
		t.Fatalf("Execute() error = %v, want ErrorCodeHomeExecutorPluginUnavailable(503)", errExec)
	}

	_, errStream := adapter.ExecuteStream(grantCtx, nil, coreexecutor.Request{
		Model:   "chat-model",
		Format:  sdktranslator.FormatOpenAIResponse,
		Payload: payload,
	}, coreexecutor.Options{
		Stream:          true,
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		ResponseFormat:  sdktranslator.FormatOpenAIResponse,
		OriginalRequest: payload,
		CompactionHooks: hooks,
	})
	var streamAuthErr *coreauth.Error
	if !errors.As(errStream, &streamAuthErr) || streamAuthErr.Code != coreauth.ErrorCodeHomeExecutorPluginUnavailable || streamAuthErr.HTTPStatus != http.StatusServiceUnavailable {
		t.Fatalf("ExecuteStream() error = %v, want ErrorCodeHomeExecutorPluginUnavailable(503)", errStream)
	}

	replayPayload := []byte(`{"model":"chat-model","input":[{"type":"compaction","id":"cmp_plugin_1","encrypted_content":"plugin-capsule-v1:abc"},{"type":"message","role":"user","content":[{"type":"input_text","text":"Continue"}]}]}`)
	replayReq := coreexecutor.Request{
		Model:   "chat-model",
		Format:  sdktranslator.FormatOpenAIResponse,
		Payload: replayPayload,
	}
	replayOpts := coreexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		ResponseFormat:  sdktranslator.FormatOpenAIResponse,
		OriginalRequest: replayPayload,
		CompactionHooks: hooks,
	}

	_, errReplayExec := adapter.Execute(grantCtx, nil, replayReq, replayOpts)
	var replayExecAuthErr *coreauth.Error
	if !errors.As(errReplayExec, &replayExecAuthErr) || replayExecAuthErr.Code != coreauth.ErrorCodeHomeExecutorPluginUnavailable || replayExecAuthErr.HTTPStatus != http.StatusServiceUnavailable {
		t.Fatalf("replay Execute() error = %v, want ErrorCodeHomeExecutorPluginUnavailable(503)", errReplayExec)
	}

	replayStreamOpts := replayOpts
	replayStreamOpts.Stream = true
	_, errReplayStream := adapter.ExecuteStream(grantCtx, nil, replayReq, replayStreamOpts)
	var replayStreamAuthErr *coreauth.Error
	if !errors.As(errReplayStream, &replayStreamAuthErr) || replayStreamAuthErr.Code != coreauth.ErrorCodeHomeExecutorPluginUnavailable || replayStreamAuthErr.HTTPStatus != http.StatusServiceUnavailable {
		t.Fatalf("replay ExecuteStream() error = %v, want ErrorCodeHomeExecutorPluginUnavailable(503)", errReplayStream)
	}

	_, errReplayCount := adapter.CountTokens(grantCtx, nil, replayReq, replayOpts)
	var replayCountAuthErr *coreauth.Error
	if !errors.As(errReplayCount, &replayCountAuthErr) || replayCountAuthErr.Code != coreauth.ErrorCodeHomeExecutorPluginUnavailable || replayCountAuthErr.HTTPStatus != http.StatusServiceUnavailable {
		t.Fatalf("replay CountTokens() error = %v, want ErrorCodeHomeExecutorPluginUnavailable(503)", errReplayCount)
	}

	if expandCalls.Load() != 0 || compactCalls.Load() != 0 || pluginCalls.Load() != 0 {
		t.Fatalf("calls expand=%d compact=%d plugin=%d, want all 0", expandCalls.Load(), compactCalls.Load(), pluginCalls.Load())
	}
}

func TestExecutorAdapterHostCompactionSummaryFailurePublishesSingleFailedUsageRecord(t *testing.T) {
	capture := newTestUsageCapturePlugin("plugin-provider")
	registerTestUsagePlugin(t, "pluginhost-compaction-failure-usage-test", capture)

	adapter := newCurrentExecutorAdapterForTest(New(), "chat-summary-fail-usage", &fakeExecutor{
		identifier: "plugin-chat",
		execute: func(_ context.Context, _ pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
			return pluginapi.ExecutorResponse{
				Payload: []byte(`{"id":"chatcmpl_trunc","object":"chat.completion","model":"chat-model","choices":[{"index":0,"message":{"role":"assistant","content":"Partial..."},"finish_reason":"length"}],"usage":{"prompt_tokens":41,"completion_tokens":9,"total_tokens":50}}`),
				Attribution: &pluginapi.UsageAttribution{
					AuthType: "oauth",
					Source:   "acct-compact-fail",
				},
				UsageMeasurements: []pluginapi.UsageMeasurement{
					{Name: "credits", Value: func() *float64 { v := 1.5; return &v }()},
				},
			}, nil
		},
	}, []sdktranslator.Format{sdktranslator.FormatOpenAI}, []sdktranslator.Format{sdktranslator.FormatOpenAI})

	auth := &coreauth.Auth{
		ID:       "auth-compact-fail",
		Provider: "plugin-provider",
		Label:    "auth-label",
	}
	payload := []byte(`{"model":"chat-model","input":"Summarize this"}`)
	_, errExec := adapter.Execute(context.Background(), auth, coreexecutor.Request{
		Model:   "chat-model",
		Format:  sdktranslator.FormatOpenAIResponse,
		Payload: payload,
	}, coreexecutor.Options{
		Alt:             "responses/compact",
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		ResponseFormat:  sdktranslator.FormatOpenAIResponse,
		OriginalRequest: payload,
	})
	if got := clienterror.HTTPStatusFromError(errExec); got != http.StatusBadGateway {
		t.Fatalf("HTTPStatusFromError() = %d, want %d (err=%v)", got, http.StatusBadGateway, errExec)
	}

	rec := capture.waitRecord(t, 5*time.Second)
	if !rec.Failed {
		t.Fatalf("usage record Failed = false, want true: %+v", rec)
	}
	if rec.Detail.InputTokens != 41 || rec.Detail.OutputTokens != 9 || rec.Detail.TotalTokens != 50 {
		t.Fatalf("usage record tokens = (%d,%d,%d), want (41,9,50)", rec.Detail.InputTokens, rec.Detail.OutputTokens, rec.Detail.TotalTokens)
	}
	if rec.Source != "acct-compact-fail" {
		t.Fatalf("usage record Source = %q, want acct-compact-fail", rec.Source)
	}
	measurements := rec.Detail.MeasurementSlice()
	if len(measurements) != 1 || measurements[0].Name != "chat-summary-fail-usage:credits" || measurements[0].Value == nil || *measurements[0].Value != 1.5 {
		t.Fatalf("usage record measurements = %+v, want [chat-summary-fail-usage:credits=1.5]", measurements)
	}

	// Drain the usage queue to confirm no duplicate record was published.
	drainTestUsageQueue(t)
	select {
	case extra := <-capture.records:
		t.Fatalf("unexpected duplicate usage record: %+v", extra)
	default:
	}
}

func TestExecutorAdapterHostCompactionRejectsNonResponsesOutputFormat(t *testing.T) {
	var calls atomic.Int32
	adapter := newCurrentExecutorAdapterForTest(New(), "chat-output-format-guard", &fakeExecutor{
		identifier: "plugin-chat",
		execute: func(_ context.Context, _ pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
			calls.Add(1)
			return pluginapi.ExecutorResponse{}, nil
		},
		executeStream: func(_ context.Context, _ pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
			calls.Add(1)
			return pluginapi.ExecutorStreamResponse{}, nil
		},
	}, []sdktranslator.Format{sdktranslator.FormatOpenAI}, []sdktranslator.Format{sdktranslator.FormatOpenAI})

	compactPayload := []byte(`{"model":"chat-model","input":"Summarize this"}`)
	_, errCompact := adapter.Execute(context.Background(), nil, coreexecutor.Request{
		Model:   "chat-model",
		Format:  sdktranslator.FormatOpenAIResponse,
		Payload: compactPayload,
	}, coreexecutor.Options{
		Alt:             "responses/compact",
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		ResponseFormat:  sdktranslator.FormatOpenAI,
		OriginalRequest: compactPayload,
	})
	if got := clienterror.HTTPStatusFromError(errCompact); got != http.StatusBadRequest {
		t.Fatalf("Execute(responses/compact, ResponseFormat=openai) status = %d, want %d (err=%v)", got, http.StatusBadRequest, errCompact)
	}

	triggerPayload := []byte(`{"model":"chat-model","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"Work"}]},{"type":"compaction_trigger"}]}`)
	_, errTrigger := adapter.Execute(context.Background(), nil, coreexecutor.Request{
		Model:   "chat-model",
		Format:  sdktranslator.FormatOpenAIResponse,
		Payload: triggerPayload,
	}, coreexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		ResponseFormat:  sdktranslator.FormatOpenAI,
		OriginalRequest: triggerPayload,
	})
	if got := clienterror.HTTPStatusFromError(errTrigger); got != http.StatusBadRequest {
		t.Fatalf("Execute(compaction_trigger, ResponseFormat=openai) status = %d, want %d (err=%v)", got, http.StatusBadRequest, errTrigger)
	}

	_, errTriggerStream := adapter.ExecuteStream(context.Background(), nil, coreexecutor.Request{
		Model:   "chat-model",
		Format:  sdktranslator.FormatOpenAIResponse,
		Payload: triggerPayload,
	}, coreexecutor.Options{
		Stream:          true,
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		ResponseFormat:  sdktranslator.FormatOpenAI,
		OriginalRequest: triggerPayload,
	})
	if got := clienterror.HTTPStatusFromError(errTriggerStream); got != http.StatusBadRequest {
		t.Fatalf("ExecuteStream(compaction_trigger, ResponseFormat=openai) status = %d, want %d (err=%v)", got, http.StatusBadRequest, errTriggerStream)
	}

	if calls.Load() != 0 {
		t.Fatalf("plugin calls = %d, want 0", calls.Load())
	}
}
