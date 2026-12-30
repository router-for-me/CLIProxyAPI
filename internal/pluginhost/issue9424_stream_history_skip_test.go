package pluginhost

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type issue9424HistoryCountingHost struct {
	*Host
	handlerToHostBytes atomic.Int64
	basePayloadCalls   atomic.Int64
	exceptPayloadCalls atomic.Int64
}

func (h *issue9424HistoryCountingHost) recordHistory(req pluginapi.StreamChunkInterceptRequest) {
	for _, chunk := range req.HistoryChunks {
		h.handlerToHostBytes.Add(int64(len(chunk)))
	}
}

func (h *issue9424HistoryCountingHost) InterceptStreamChunk(ctx context.Context, req pluginapi.StreamChunkInterceptRequest) pluginapi.StreamChunkInterceptResponse {
	if req.ChunkIndex != pluginapi.StreamChunkHeaderInitIndex {
		h.basePayloadCalls.Add(1)
		h.recordHistory(req)
	}
	return h.Host.InterceptStreamChunk(ctx, req)
}

func (h *issue9424HistoryCountingHost) InterceptStreamChunkExcept(ctx context.Context, req pluginapi.StreamChunkInterceptRequest, skipPluginID string) pluginapi.StreamChunkInterceptResponse {
	if req.ChunkIndex != pluginapi.StreamChunkHeaderInitIndex {
		h.exceptPayloadCalls.Add(1)
		h.recordHistory(req)
	}
	return h.Host.InterceptStreamChunkExcept(ctx, req, skipPluginID)
}

func TestIssue9424_StreamChunkPayloadIncludesHistoryExcept(t *testing.T) {
	var nilHost *Host
	if nilHost.StreamChunkPayloadIncludesHistory() || nilHost.StreamChunkPayloadIncludesHistoryExcept("legacy") {
		t.Fatal("nil Host reported history inclusion = true, want false")
	}

	noopStream := responseInterceptorFunc{
		interceptStreamChunk: func(_ context.Context, req pluginapi.StreamChunkInterceptRequest) (pluginapi.StreamChunkInterceptResponse, error) {
			return pluginapi.StreamChunkInterceptResponse{Body: req.Body}, nil
		},
	}

	legacyA := capabilityRecord{
		id: "legacy-a",
		plugin: pluginapi.Plugin{
			SchemaVersion: 4,
			Capabilities: pluginapi.Capabilities{
				StreamChunkInterceptor: noopStream,
			},
		},
	}
	legacyB := capabilityRecord{
		id: "legacy-b",
		plugin: pluginapi.Plugin{
			SchemaVersion: 4,
			Capabilities: pluginapi.Capabilities{
				StreamChunkInterceptor: noopStream,
			},
		},
	}
	legacyResponseOnly := capabilityRecord{
		id: "legacy-response-only",
		plugin: pluginapi.Plugin{
			SchemaVersion: 4,
			Capabilities: pluginapi.Capabilities{
				ResponseInterceptor: responseInterceptorFunc{},
			},
		},
	}
	modern := capabilityRecord{
		id: "modern",
		plugin: pluginapi.Plugin{
			SchemaVersion: pluginabi.SchemaVersion,
			Capabilities: pluginapi.Capabilities{
				StreamChunkInterceptor: noopStream,
			},
		},
	}

	mixed := newHostWithRecords(legacyA, modern, legacyResponseOnly)
	if !mixed.StreamChunkPayloadIncludesHistory() {
		t.Fatal("StreamChunkPayloadIncludesHistory() = false, want true when legacy-a is active")
	}
	if !mixed.StreamChunkPayloadIncludesHistoryExcept("") {
		t.Fatal("StreamChunkPayloadIncludesHistoryExcept(empty) = false, want true")
	}
	if mixed.StreamChunkPayloadIncludesHistoryExcept("legacy-a") {
		t.Fatal("StreamChunkPayloadIncludesHistoryExcept(legacy-a) = true, want false when only legacy-a needs history")
	}
	if mixed.StreamChunkPayloadIncludesHistoryExcept("  legacy-a  ") {
		t.Fatal("StreamChunkPayloadIncludesHistoryExcept(padded legacy-a) = true, want false")
	}
	if !mixed.StreamChunkPayloadIncludesHistoryExcept("modern") {
		t.Fatal("StreamChunkPayloadIncludesHistoryExcept(modern) = false, want true when legacy-a is not skipped")
	}

	twoLegacy := newHostWithRecords(legacyA, legacyB, modern)
	if !twoLegacy.StreamChunkPayloadIncludesHistoryExcept("legacy-a") {
		t.Fatal("StreamChunkPayloadIncludesHistoryExcept(legacy-a) = false, want true while legacy-b is active")
	}
	twoLegacy.fusePlugin("legacy-b", "test", "boom")
	if twoLegacy.StreamChunkPayloadIncludesHistoryExcept("legacy-a") {
		t.Fatal("StreamChunkPayloadIncludesHistoryExcept(legacy-a) = true after legacy-b fused, want false")
	}
}

func TestIssue9424_NestedStreamSkipsLegacyHistoryCopies(t *testing.T) {
	model := "issue9424-nested-history-skip"

	runStream := func(t *testing.T, payloads [][]byte, host handlers.PluginInterceptorHost, skipID string) {
		t.Helper()
		exec := &issue8981StaticExecutor{
			stream: func(_ context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
				chunks := make(chan coreexecutor.StreamChunk, len(payloads))
				for _, payload := range payloads {
					chunks <- coreexecutor.StreamChunk{Payload: append([]byte(nil), payload...)}
				}
				close(chunks)
				return &coreexecutor.StreamResult{
					Headers: http.Header{"X-Upstream": []string{"stream"}},
					Chunks:  chunks,
				}, nil
			},
		}
		handler := newIssue8981TestHandler(t, model, exec)
		handler.SetPluginHost(host)

		streamRes, errStream := handler.ExecuteModelStream(context.Background(), handlers.ModelExecutionRequest{
			EntryProtocol:           "openai",
			ExitProtocol:            "openai",
			Model:                   model,
			Stream:                  true,
			Body:                    []byte(fmt.Sprintf(`{"model":%q,"stream":true}`, model)),
			SkipInterceptorPluginID: skipID,
		})
		if errStream != nil {
			t.Fatalf("ExecuteModelStream() error = %+v", errStream)
		}
		delivered := 0
		for chunk := range streamRes.Chunks {
			if chunk.Err != nil {
				t.Fatalf("unexpected stream error: %+v", chunk.Err)
			}
			delivered++
		}
		if delivered != len(payloads) {
			t.Fatalf("delivered chunks = %d, want %d", delivered, len(payloads))
		}
	}

	t.Run("SkippedLegacyWithActiveModernAvoidsHistoryCopies", func(t *testing.T) {
		var legacyCalls atomic.Int64
		var modernPayloadCalls atomic.Int64
		var legacyHistoryBytes atomic.Int64
		var modernHistoryBytes atomic.Int64

		baseHost := newHostWithRecords(
			capabilityRecord{
				id: "legacy",
				plugin: pluginapi.Plugin{
					SchemaVersion: 4,
					Capabilities: pluginapi.Capabilities{
						StreamChunkInterceptor: responseInterceptorFunc{
							interceptStreamChunk: func(_ context.Context, req pluginapi.StreamChunkInterceptRequest) (pluginapi.StreamChunkInterceptResponse, error) {
								legacyCalls.Add(1)
								for _, item := range req.HistoryChunks {
									legacyHistoryBytes.Add(int64(len(item)))
								}
								return pluginapi.StreamChunkInterceptResponse{Body: req.Body}, nil
							},
						},
					},
				},
			},
			capabilityRecord{
				id: "modern",
				plugin: pluginapi.Plugin{
					SchemaVersion: pluginabi.SchemaVersion,
					Capabilities: pluginapi.Capabilities{
						StreamChunkInterceptor: responseInterceptorFunc{
							interceptStreamChunk: func(_ context.Context, req pluginapi.StreamChunkInterceptRequest) (pluginapi.StreamChunkInterceptResponse, error) {
								if req.ChunkIndex != pluginapi.StreamChunkHeaderInitIndex {
									modernPayloadCalls.Add(1)
								}
								for _, item := range req.HistoryChunks {
									modernHistoryBytes.Add(int64(len(item)))
								}
								return pluginapi.StreamChunkInterceptResponse{Body: req.Body}, nil
							},
						},
					},
				},
			},
		)
		spy := &issue9424HistoryCountingHost{Host: baseHost}

		payloads := make([][]byte, 0, 17)
		frame := append([]byte("data: "), bytes.Repeat([]byte("x"), 4096)...)
		frame = append(frame, '\n', '\n')
		for i := 0; i < 16; i++ {
			payloads = append(payloads, frame)
		}
		payloads = append(payloads, []byte("data: [DONE]\n\n"))

		runStream(t, payloads, spy, "legacy")

		if legacyCalls.Load() != 0 {
			t.Fatalf("skipped legacy interceptor calls = %d, want 0", legacyCalls.Load())
		}
		if modernPayloadCalls.Load() != int64(len(payloads)) {
			t.Fatalf("modern payload calls = %d, want %d", modernPayloadCalls.Load(), len(payloads))
		}
		if spy.exceptPayloadCalls.Load() != int64(len(payloads)) {
			t.Fatalf("InterceptStreamChunkExcept payload calls = %d, want %d", spy.exceptPayloadCalls.Load(), len(payloads))
		}
		if spy.handlerToHostBytes.Load() != 0 {
			t.Fatalf("handler-to-host HistoryChunks bytes = %d, want 0 when only legacy plugin is skipped", spy.handlerToHostBytes.Load())
		}
		if legacyHistoryBytes.Load() != 0 || modernHistoryBytes.Load() != 0 {
			t.Fatalf("plugin HistoryChunks bytes = legacy:%d modern:%d, want 0/0", legacyHistoryBytes.Load(), modernHistoryBytes.Load())
		}
	})

	t.Run("NonSkippedLegacyStillReceivesHistoryWindow", func(t *testing.T) {
		var mu sync.Mutex
		var legacyHistories [][][]byte
		var modernHistoryBytes atomic.Int64

		baseHost := newHostWithRecords(
			capabilityRecord{
				id: "legacy",
				plugin: pluginapi.Plugin{
					SchemaVersion: 4,
					Capabilities: pluginapi.Capabilities{
						StreamChunkInterceptor: responseInterceptorFunc{
							interceptStreamChunk: func(_ context.Context, req pluginapi.StreamChunkInterceptRequest) (pluginapi.StreamChunkInterceptResponse, error) {
								if req.ChunkIndex != pluginapi.StreamChunkHeaderInitIndex {
									mu.Lock()
									legacyHistories = append(legacyHistories, cloneByteSlices(req.HistoryChunks))
									mu.Unlock()
								}
								return pluginapi.StreamChunkInterceptResponse{Body: req.Body}, nil
							},
						},
					},
				},
			},
			capabilityRecord{
				id: "modern",
				plugin: pluginapi.Plugin{
					SchemaVersion: pluginabi.SchemaVersion,
					Capabilities: pluginapi.Capabilities{
						StreamChunkInterceptor: responseInterceptorFunc{
							interceptStreamChunk: func(_ context.Context, req pluginapi.StreamChunkInterceptRequest) (pluginapi.StreamChunkInterceptResponse, error) {
								for _, item := range req.HistoryChunks {
									modernHistoryBytes.Add(int64(len(item)))
								}
								return pluginapi.StreamChunkInterceptResponse{Body: req.Body}, nil
							},
						},
					},
				},
			},
		)
		spy := &issue9424HistoryCountingHost{Host: baseHost}

		payloads := [][]byte{[]byte("chunk-0"), []byte("chunk-1")}
		runStream(t, payloads, spy, "")

		if spy.basePayloadCalls.Load() != 2 {
			t.Fatalf("InterceptStreamChunk payload calls = %d, want 2", spy.basePayloadCalls.Load())
		}
		if spy.handlerToHostBytes.Load() != int64(len(payloads[0])) {
			t.Fatalf("handler-to-host HistoryChunks bytes = %d, want %d", spy.handlerToHostBytes.Load(), len(payloads[0]))
		}
		if modernHistoryBytes.Load() != 0 {
			t.Fatalf("modern HistoryChunks bytes = %d, want 0", modernHistoryBytes.Load())
		}
		mu.Lock()
		defer mu.Unlock()
		if len(legacyHistories) != 2 {
			t.Fatalf("legacy payload calls = %d, want 2", len(legacyHistories))
		}
		if len(legacyHistories[0]) != 0 {
			t.Fatalf("legacy chunk 0 history = %#v, want empty", legacyHistories[0])
		}
		if len(legacyHistories[1]) != 1 || string(legacyHistories[1][0]) != "chunk-0" {
			t.Fatalf("legacy chunk 1 history = %#v, want ['chunk-0']", legacyHistories[1])
		}
	})

	t.Run("RemainingNonSkippedLegacyStillReceivesHistoryWindow", func(t *testing.T) {
		var legacyACalls atomic.Int64
		var mu sync.Mutex
		var legacyBHistories [][][]byte
		var modernHistoryBytes atomic.Int64

		baseHost := newHostWithRecords(
			capabilityRecord{
				id: "legacy-a",
				plugin: pluginapi.Plugin{
					SchemaVersion: 4,
					Capabilities: pluginapi.Capabilities{
						StreamChunkInterceptor: responseInterceptorFunc{
							interceptStreamChunk: func(_ context.Context, req pluginapi.StreamChunkInterceptRequest) (pluginapi.StreamChunkInterceptResponse, error) {
								legacyACalls.Add(1)
								return pluginapi.StreamChunkInterceptResponse{Body: req.Body}, nil
							},
						},
					},
				},
			},
			capabilityRecord{
				id: "legacy-b",
				plugin: pluginapi.Plugin{
					SchemaVersion: 4,
					Capabilities: pluginapi.Capabilities{
						StreamChunkInterceptor: responseInterceptorFunc{
							interceptStreamChunk: func(_ context.Context, req pluginapi.StreamChunkInterceptRequest) (pluginapi.StreamChunkInterceptResponse, error) {
								if req.ChunkIndex != pluginapi.StreamChunkHeaderInitIndex {
									mu.Lock()
									legacyBHistories = append(legacyBHistories, cloneByteSlices(req.HistoryChunks))
									mu.Unlock()
								}
								return pluginapi.StreamChunkInterceptResponse{Body: req.Body}, nil
							},
						},
					},
				},
			},
			capabilityRecord{
				id: "modern",
				plugin: pluginapi.Plugin{
					SchemaVersion: pluginabi.SchemaVersion,
					Capabilities: pluginapi.Capabilities{
						StreamChunkInterceptor: responseInterceptorFunc{
							interceptStreamChunk: func(_ context.Context, req pluginapi.StreamChunkInterceptRequest) (pluginapi.StreamChunkInterceptResponse, error) {
								for _, item := range req.HistoryChunks {
									modernHistoryBytes.Add(int64(len(item)))
								}
								return pluginapi.StreamChunkInterceptResponse{Body: req.Body}, nil
							},
						},
					},
				},
			},
		)
		spy := &issue9424HistoryCountingHost{Host: baseHost}

		payloads := [][]byte{[]byte("chunk-0"), []byte("chunk-1")}
		runStream(t, payloads, spy, "legacy-a")

		if legacyACalls.Load() != 0 {
			t.Fatalf("skipped legacy-a calls = %d, want 0", legacyACalls.Load())
		}
		if spy.handlerToHostBytes.Load() != int64(len(payloads[0])) {
			t.Fatalf("handler-to-host HistoryChunks bytes = %d, want %d", spy.handlerToHostBytes.Load(), len(payloads[0]))
		}
		if modernHistoryBytes.Load() != 0 {
			t.Fatalf("modern HistoryChunks bytes = %d, want 0", modernHistoryBytes.Load())
		}
		mu.Lock()
		defer mu.Unlock()
		if len(legacyBHistories) != 2 || len(legacyBHistories[1]) != 1 || string(legacyBHistories[1][0]) != "chunk-0" {
			t.Fatalf("legacy-b histories = %#v, want chunk-0 on second payload", legacyBHistories)
		}
	})
}
