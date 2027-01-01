package executor

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	claudeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func stringSharesBackingBytes(s string, buf []byte) bool {
	if len(s) == 0 || len(buf) == 0 {
		return false
	}
	strPtr := uintptr(unsafe.Pointer(unsafe.StringData(s)))
	bufStart := uintptr(unsafe.Pointer(unsafe.SliceData(buf)))
	bufEnd := bufStart + uintptr(len(buf))
	runtime.KeepAlive(buf)
	runtime.KeepAlive(s)
	return strPtr >= bufStart && strPtr < bufEnd
}

func liveHeapBytesAfterGC() uint64 {
	runtime.GC()
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return ms.HeapAlloc
}

func TestSyncClaudeSentPredecessorFromFinalDocDetachesRequestBuffer(t *testing.T) {
	t.Run("direct_doc_does_not_alias_input_buffer", func(t *testing.T) {
		padding := strings.Repeat("x", 1<<20)
		cases := []struct {
			name string
			raw  string
			want string
		}{
			{name: "exact", raw: "msg_019478exact", want: "msg_019478exact"},
			{name: "padded", raw: "  msg_019478padded  ", want: "msg_019478padded"},
		}
		for _, tc := range cases {
			body := []byte(`{"messages":[{"role":"user","content":"` + padding + `"}],"diagnostics":{"previous_message_id":"` + tc.raw + `"}}`)
			state := claudeDiagnosticsRequestState{key: "test-key"}
			syncClaudeSentPredecessorFromFinalDoc(&state, ojson.NewDoc(body))
			if state.sentPreviousMessageID != tc.want {
				t.Fatalf("%s: sentPreviousMessageID = %q, want %q", tc.name, state.sentPreviousMessageID, tc.want)
			}
			if stringSharesBackingBytes(state.sentPreviousMessageID, body) {
				t.Fatalf("%s: sentPreviousMessageID aliases the %d-byte request body buffer", tc.name, len(body))
			}
		}
	})

	t.Run("repeated_sync_does_not_retain_request_buffers_on_heap", func(t *testing.T) {
		const (
			iterations  = 24
			payloadSize = 1 << 20
			maxDelta    = 8 << 20
		)
		ids := make([]string, 0, iterations)
		before := liveHeapBytesAfterGC()
		for i := range iterations {
			id := fmt.Sprintf("msg_%08d", i)
			body := []byte(`{"messages":[{"role":"user","content":"` + strings.Repeat("x", payloadSize) + `"}],"diagnostics":{"previous_message_id":"` + id + `"}}`)
			doc := ojson.NewDoc(body)
			state := claudeDiagnosticsRequestState{key: "test-heap"}
			syncClaudeSentPredecessorFromFinalDoc(&state, doc)
			if state.sentPreviousMessageID != id {
				t.Fatalf("iteration %d: sentPreviousMessageID = %q, want %q", i, state.sentPreviousMessageID, id)
			}
			ids = append(ids, state.sentPreviousMessageID)
		}
		after := liveHeapBytesAfterGC()
		runtime.KeepAlive(ids)
		var delta int64
		if after > before {
			delta = int64(after - before)
		}
		if delta > maxDelta {
			t.Fatalf("live heap delta for %d synced IDs = %d bytes, want <= %d bytes", iterations, delta, maxDelta)
		}
	})
}

func TestClaudeExecutorContinuityDoesNotRetainRequestBodies(t *testing.T) {
	for _, stream := range []bool{false, true} {
		mode := "execute"
		if stream {
			mode = "stream"
		}
		t.Run(mode, func(t *testing.T) {
			helps.ResetClaudeDiagnosticsForTest()
			defer helps.ResetClaudeDiagnosticsForTest()

			var seq atomic.Int64
			var prevIDCount atomic.Int64
			transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				rawReq, errRead := io.ReadAll(req.Body)
				if errRead != nil {
					return nil, errRead
				}
				if prev := ojson.GetBytesNoCopy(rawReq, "diagnostics.previous_message_id"); prev.Type == ojson.String && prev.String() != "" {
					prevIDCount.Add(1)
				}
				n := seq.Add(1)
				msgID := fmt.Sprintf("msg_9478_%s_%04d", mode, n)
				reqID := fmt.Sprintf("req_9478_%s_%04d", mode, n)
				header := http.Header{"request-id": []string{reqID}}
				if stream {
					header.Set("Content-Type", "text/event-stream")
					sse := fmt.Sprintf(
						"event: message_start\ndata: "+`{"type":"message_start","message":{"id":%q,"type":"message","role":"assistant","model":"claude-opus-5","content":[],"usage":{"input_tokens":1,"output_tokens":0}}}`+"\n\n"+
							"event: content_block_start\ndata: "+`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`+"\n\n"+
							"event: content_block_delta\ndata: "+`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"reply-%d"}}`+"\n\n"+
							"event: content_block_stop\ndata: "+`{"type":"content_block_stop","index":0}`+"\n\n"+
							"event: message_delta\ndata: "+`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`+"\n\n"+
							"event: message_stop\ndata: "+`{"type":"message_stop"}`+"\n\n",
						msgID, n,
					)
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     header,
						Body:       io.NopCloser(strings.NewReader(sse)),
						Request:    req,
					}, nil
				}
				header.Set("Content-Type", "application/json")
				respJSON := fmt.Sprintf(
					`{"id":%q,"type":"message","model":"claude-opus-5","role":"assistant","content":[{"type":"text","text":"reply-%d"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`,
					msgID, n,
				)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     header,
					Body:       io.NopCloser(strings.NewReader(respJSON)),
					Request:    req,
				}, nil
			})

			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
			deviceIDs := []string{"0000000000000000000000000000000000000000000000000000000000000000"}
			testID := uuid.NewString()
			auth := &cliproxyauth.Auth{
				ID:         "issue-9478-" + mode + "-" + testID,
				Attributes: map[string]string{"api_key": "sk-ant-oat-issue-9478", "cloak_mode": "always"},
				Metadata: map[string]any{
					"account_uuid":                        "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
					claudeauth.ClaudeDeviceIDsMetadataKey: deviceIDs,
				},
			}
			exec := NewClaudeExecutor(&config.Config{})
			opts := cliproxyexecutor.Options{
				SourceFormat: sdktranslator.FormatClaude,
			}

			send := func(payload []byte) {
				req := cliproxyexecutor.Request{Model: "claude-opus-5", Payload: payload}
				if stream {
					st, errStream := exec.ExecuteStream(ctx, auth, req, opts)
					if errStream != nil {
						t.Fatalf("ExecuteStream() error = %v", errStream)
					}
					for chunk := range st.Chunks {
						if chunk.Err != nil {
							t.Fatalf("stream chunk error = %v", chunk.Err)
						}
					}
					return
				}
				if _, errExec := exec.Execute(ctx, auth, req, opts); errExec != nil {
					t.Fatalf("Execute() error = %v", errExec)
				}
			}

			// Warm up once before taking the heap baseline so one-time caches/pools settle.
			send([]byte(`{"model":"claude-opus-5","max_tokens":64,"messages":[{"role":"user","content":"warmup"}]}`))
			helps.ResetClaudeDiagnosticsForTest()
			prevIDCount.Store(0)

			before := liveHeapBytesAfterGC()
			const (
				conversations = 8
				payloadSize   = 1 << 20
				maxDelta      = 8 << 20
			)
			for c := range conversations {
				turn1 := []byte(fmt.Sprintf(`{"model":"claude-opus-5","max_tokens":64,"messages":[{"role":"user","content":"conv-%d-turn-1"}]}`, c))
				send(turn1)
				reply1 := fmt.Sprintf("reply-%d", seq.Load())

				largePad2 := strings.Repeat("a", payloadSize)
				turn2 := []byte(fmt.Sprintf(`{"model":"claude-opus-5","max_tokens":64,"messages":[{"role":"user","content":"conv-%d-turn-1"},{"role":"assistant","content":%q},{"role":"user","content":"conv-%d-turn-2-%s"}]}`, c, reply1, c, largePad2))
				send(turn2)
				reply2 := fmt.Sprintf("reply-%d", seq.Load())

				largePad3 := strings.Repeat("b", payloadSize)
				turn3 := []byte(fmt.Sprintf(`{"model":"claude-opus-5","max_tokens":64,"messages":[{"role":"user","content":"conv-%d-turn-1"},{"role":"assistant","content":%q},{"role":"user","content":"conv-%d-turn-2-%s"},{"role":"assistant","content":%q},{"role":"user","content":"conv-%d-turn-3-%s"}]}`, c, reply1, c, largePad2, reply2, c, largePad3))
				send(turn3)
			}

			if gotPrev := prevIDCount.Load(); gotPrev != int64(conversations*2) {
				t.Fatalf("%s observed %d requests with non-empty diagnostics.previous_message_id, want %d", mode, gotPrev, conversations*2)
			}

			after := liveHeapBytesAfterGC()
			var delta int64
			if after > before {
				delta = int64(after - before)
			}
			// 8 conversations * (1 MiB turn2 + 2 MiB turn3) = ~24 MiB would remain
			// pinned in claudeDiagnosticsState if previous_message_id aliases the
			// request JSON buffer.
			if delta > maxDelta {
				t.Fatalf("%s retained %d bytes on live heap after GC (want <= %d bytes)", mode, delta, maxDelta)
			}
		})
	}
}
