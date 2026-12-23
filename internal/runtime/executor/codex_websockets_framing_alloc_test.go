package executor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

var benchmarkFrameCodexWebsocketOutput []byte

func TestFrameCodexWebsocketRequestBodyReusesCanonicalResponseCreate(t *testing.T) {
	largeImage := strings.Repeat("A", 64<<10)
	cases := []struct {
		name string
		body []byte
	}{
		{
			name: "first_field",
			body: []byte(`{"type":"response.create","model":"gpt-5.4","input":[{"role":"user","content":[{"type":"input_image","image_url":"data:image/jpeg;base64,` + largeImage + `"}]}]}`),
		},
		{
			name: "later_field_with_whitespace",
			body: []byte(`  {"model":"gpt-5.4","input":[{"role":"user","content":[{"type":"input_image","image_url":"data:image/jpeg;base64,` + largeImage + `"}]}],"type": "response.create"}  `),
		},
		{
			name: "duplicate_first_canonical",
			body: []byte(`{"type":"response.create","model":"gpt-5.4","type":"response.append"}`),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := frameCodexWebsocketRequestBody(tc.body)
			if !bytes.Equal(got, tc.body) {
				t.Fatalf("framed payload changed: len(got)=%d len(body)=%d", len(got), len(tc.body))
			}
			if len(got) > 0 && &got[0] != &tc.body[0] {
				t.Fatalf("frameCodexWebsocketRequestBody allocated a new buffer for already-canonical response.create payload")
			}

			allocs := testing.AllocsPerRun(10, func() {
				benchmarkFrameCodexWebsocketOutput = frameCodexWebsocketRequestBody(tc.body)
			})
			if allocs != 0 {
				t.Fatalf("frameCodexWebsocketRequestBody allocs = %v, want 0", allocs)
			}
		})
	}
}

func TestFrameCodexWebsocketRequestBodyNormalizesNonCanonicalType(t *testing.T) {
	if got := frameCodexWebsocketRequestBody(nil); got != nil {
		t.Fatalf("frameCodexWebsocketRequestBody(nil) = %q, want nil", got)
	}
	if got := frameCodexWebsocketRequestBody([]byte{}); got != nil {
		t.Fatalf("frameCodexWebsocketRequestBody(empty) = %q, want nil", got)
	}

	cases := []struct {
		name string
		body []byte
		want []byte
	}{
		{
			name: "missing_type",
			body: []byte(`{"model":"gpt-5.4","input":[]}`),
			want: []byte(`{"model":"gpt-5.4","input":[],"type":"response.create"}`),
		},
		{
			name: "other_event_type",
			body: []byte(`{"type":"response.append","model":"gpt-5.4"}`),
			want: []byte(`{"type":"response.create","model":"gpt-5.4"}`),
		},
		{
			name: "escaped_response_create",
			body: []byte(`{"type":"\u0072esponse.create","model":"gpt-5.4"}`),
			want: []byte(`{"type":"response.create","model":"gpt-5.4"}`),
		},
		{
			name: "null_type",
			body: []byte(`{"type":null,"model":"gpt-5.4"}`),
			want: []byte(`{"type":"response.create","model":"gpt-5.4"}`),
		},
		{
			name: "numeric_type",
			body: []byte(`{"type":123,"model":"gpt-5.4"}`),
			want: []byte(`{"type":"response.create","model":"gpt-5.4"}`),
		},
		{
			name: "nested_type_only",
			body: []byte(`{"model":"gpt-5.4","input":[{"type":"response.create"}]}`),
			want: []byte(`{"model":"gpt-5.4","input":[{"type":"response.create"}],"type":"response.create"}`),
		},
		{
			name: "duplicate_first_non_canonical",
			body: []byte(`{"type":"response.append","type":"response.create","model":"gpt-5.4"}`),
			want: []byte(`{"type":"response.create","type":"response.create","model":"gpt-5.4"}`),
		},
		{
			name: "json_array",
			body: []byte(`[{"type":"response.create"}]`),
			want: []byte(`[{"type":"response.create"}]`),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := frameCodexWebsocketRequestBody(tc.body)
			if !bytes.Equal(got, tc.want) {
				t.Fatalf("frameCodexWebsocketRequestBody(%s) = %s, want %s", tc.body, got, tc.want)
			}
		})
	}
}

func makeCodexWSLargeImagePayload(withType bool, imageBytes int) []byte {
	var b strings.Builder
	b.Grow(imageBytes + 256)
	b.WriteByte('{')
	if withType {
		b.WriteString(`"type":"response.create",`)
	}
	b.WriteString(`"model":"gpt-5.4","input":[{"role":"user","content":[{"type":"input_image","image_url":"data:image/jpeg;base64,`)
	b.WriteString(strings.Repeat("A", imageBytes))
	b.WriteString(`"}]}]}`)
	return []byte(b.String())
}

func newCodexWSMockServer(t testing.TB, capture func([]byte)) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var dials atomic.Int32
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dials.Add(1)
		conn, errUpgrade := upgrader.Upgrade(w, r, nil)
		if errUpgrade != nil {
			t.Errorf("upgrade websocket: %v", errUpgrade)
			return
		}
		defer func() {
			if errClose := conn.Close(); errClose != nil && !errors.Is(errClose, net.ErrClosed) {
				log.Errorf("test websocket server close error: %v", errClose)
			}
		}()

		if capture != nil {
			_, msg, errRead := conn.ReadMessage()
			if errRead != nil {
				return
			}
			capture(bytes.Clone(msg))
		} else {
			_, reader, errReader := conn.NextReader()
			if errReader != nil {
				return
			}
			if _, errCopy := io.Copy(io.Discard, reader); errCopy != nil {
				return
			}
		}

		completed := []byte(`{"type":"response.completed","response":{"id":"resp_1","object":"response","created_at":0,"status":"completed","model":"gpt-5.4","output":[]}}`)
		if errWrite := conn.WriteMessage(websocket.TextMessage, completed); errWrite != nil {
			return
		}
	}))
	return server, &dials
}

func TestCodexWebsocketsWriteRetryReusesFramedBody(t *testing.T) {
	gin.SetMode(gin.TestMode)
	wsCompressionDisabled := false

	for _, stream := range []bool{false, true} {
		mode := "execute"
		if stream {
			mode = "stream"
		}
		t.Run(mode, func(t *testing.T) {
			// 1. Verify retry behavior, transmitted frame, and diagnostic logs stay intact.
			for _, withType := range []bool{false, true} {
				caseName := "missing_type"
				if withType {
					caseName = "already_response_create"
				}
				t.Run("behavior_"+caseName, func(t *testing.T) {
					captured := make(chan []byte, 1)
					server, dials := newCodexWSMockServer(t, func(msg []byte) {
						select {
						case captured <- msg:
						default:
						}
					})
					defer server.Close()

					var writes atomic.Int32
					testWebsocketWritePayloadHook = func(conn *websocket.Conn) {
						if writes.Add(1) == 1 {
							_ = conn.SetWriteDeadline(time.Now().Add(-time.Second))
						}
					}
					defer func() { testWebsocketWritePayloadHook = nil }()

					exec := NewCodexWebsocketsExecutor(&config.Config{
						SDKConfig: config.SDKConfig{
							DisableImageGeneration: config.DisableImageGenerationAll,
						},
						Codex: config.CodexConfig{
							WebsocketCompression: &wsCompressionDisabled,
						},
					})
					sessionID := "sess-9230-behavior-" + mode + "-" + caseName
					defer exec.CloseExecutionSession(sessionID)

					ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
					ctx := context.WithValue(context.Background(), "gin", ginCtx)
					auth := &cliproxyauth.Auth{
						ID:         "codex-ws-9230-" + mode + "-" + caseName,
						Attributes: map[string]string{"api_key": "sk-test", "base_url": server.URL},
					}
					payload := makeCodexWSLargeImagePayload(withType, 1024)
					req := cliproxyexecutor.Request{
						Model:   "gpt-5.4",
						Payload: payload,
					}
					opts := cliproxyexecutor.Options{
						SourceFormat:    sdktranslator.FormatOpenAIResponse,
						ResponseFormat:  sdktranslator.FormatOpenAIResponse,
						OriginalRequest: payload,
						Metadata: map[string]any{
							cliproxyexecutor.ExecutionSessionMetadataKey: sessionID,
						},
					}

					if stream {
						res, errStream := exec.ExecuteStream(ctx, auth, req, opts)
						if errStream != nil {
							t.Fatalf("ExecuteStream() error = %v", errStream)
						}
						for chunk := range res.Chunks {
							if chunk.Err != nil {
								t.Fatalf("ExecuteStream chunk error = %v", chunk.Err)
							}
						}
					} else {
						if _, errExec := exec.Execute(ctx, auth, req, opts); errExec != nil {
							t.Fatalf("Execute() error = %v", errExec)
						}
					}

					if writes.Load() != 2 || dials.Load() != 2 {
						t.Fatalf("writes=%d dials=%d, want 2/2", writes.Load(), dials.Load())
					}

					var gotFrame []byte
					select {
					case gotFrame = <-captured:
					case <-time.After(5 * time.Second):
						t.Fatal("timed out waiting for retried websocket frame")
					}
					if gotType := ojson.GetBytesNoCopy(gotFrame, "type").String(); gotType != "response.create" {
						t.Fatalf("transmitted frame type = %q, want response.create", gotType)
					}
					if gotModel := ojson.GetBytesNoCopy(gotFrame, "model").String(); gotModel != "gpt-5.4" {
						t.Fatalf("transmitted frame model = %q, want gpt-5.4", gotModel)
					}

					rawLogs, exists := ginCtx.Get(logging.DeferredAPIRequestContextKey)
					if !exists {
						t.Fatal("expected deferred API request logs for initial and retry attempts")
					}
					requests, ok := rawLogs.([]logging.DeferredAPIRequest)
					if !ok || len(requests) != 2 {
						t.Fatalf("deferred API request logs = %T len=%d, want 2", rawLogs, len(requests))
					}
					for idx, render := range requests {
						if !bytes.Contains(render(), gotFrame) {
							t.Fatalf("deferred request log %d missing transmitted frame", idx)
						}
					}
				})
			}

			// 2. Verify write retry does not repeat request-sized framing allocation, and
			// already-framed response.create payloads avoid extra framing allocations end-to-end.
			const imageBytes = 4 << 20
			const maxRetryExtraBytes = 1 << 20
			const maxFramedRetryTotalBytes = 6 << 20

			runMeasured := func(payload []byte, label string, failFirstWrite bool) testing.BenchmarkResult {
				prevLevel := log.GetLevel()
				log.SetLevel(log.ErrorLevel)
				defer log.SetLevel(prevLevel)

				server, _ := newCodexWSMockServer(t, nil)
				defer server.Close()

				exec := NewCodexWebsocketsExecutor(&config.Config{
					SDKConfig: config.SDKConfig{
						DisableImageGeneration: config.DisableImageGenerationAll,
					},
					Codex: config.CodexConfig{
						WebsocketCompression: &wsCompressionDisabled,
					},
				})
				auth := &cliproxyauth.Auth{
					ID:         "codex-ws-9230-alloc-" + mode + "-" + label,
					Attributes: map[string]string{"api_key": "sk-test", "base_url": server.URL},
				}
				req := cliproxyexecutor.Request{
					Model:   "gpt-5.4",
					Payload: payload,
				}

				var iterWrites atomic.Int32
				if failFirstWrite {
					testWebsocketWritePayloadHook = func(conn *websocket.Conn) {
						if iterWrites.Add(1) == 1 {
							_ = conn.SetWriteDeadline(time.Now().Add(-time.Second))
						}
					}
					defer func() { testWebsocketWritePayloadHook = nil }()
				}

				var benchErr error
				res := testing.Benchmark(func(b *testing.B) {
					b.ReportAllocs()
					for i := 0; i < b.N; i++ {
						iterWrites.Store(0)
						sessionID := fmt.Sprintf("sess-9230-alloc-%s-%s-%t-%d", mode, label, failFirstWrite, i)
						opts := cliproxyexecutor.Options{
							SourceFormat:    sdktranslator.FormatOpenAIResponse,
							ResponseFormat:  sdktranslator.FormatOpenAIResponse,
							OriginalRequest: payload,
							Metadata: map[string]any{
								cliproxyexecutor.ExecutionSessionMetadataKey: sessionID,
							},
						}
						if stream {
							streamRes, errStream := exec.ExecuteStream(context.Background(), auth, req, opts)
							if errStream != nil {
								benchErr = fmt.Errorf("ExecuteStream: %w", errStream)
								exec.CloseExecutionSession(sessionID)
								b.Fatal(benchErr)
							}
							for chunk := range streamRes.Chunks {
								if chunk.Err != nil {
									benchErr = fmt.Errorf("ExecuteStream chunk: %w", chunk.Err)
									exec.CloseExecutionSession(sessionID)
									b.Fatal(benchErr)
								}
							}
						} else {
							if _, errExec := exec.Execute(context.Background(), auth, req, opts); errExec != nil {
								benchErr = fmt.Errorf("Execute: %w", errExec)
								exec.CloseExecutionSession(sessionID)
								b.Fatal(benchErr)
							}
						}
						exec.CloseExecutionSession(sessionID)
						if failFirstWrite && iterWrites.Load() != 2 {
							benchErr = fmt.Errorf("retry iteration writes = %d, want 2", iterWrites.Load())
							b.Fatal(benchErr)
						}
					}
				})
				if benchErr != nil {
					t.Fatalf("%s (%s, failFirstWrite=%t) benchmark failed: %v", mode, label, failFirstWrite, benchErr)
				}
				if res.N == 0 {
					t.Fatalf("%s (%s, failFirstWrite=%t) benchmark completed 0 iterations", mode, label, failFirstWrite)
				}
				return res
			}

			// Use a payload without "type" so framing allocates whenever called; this isolates
			// retry frame reuse from the canonical response.create fast path.
			missingTypePayload := makeCodexWSLargeImagePayload(false, imageBytes)
			baselineRes := runMeasured(missingTypePayload, "missing", false)
			retryRes := runMeasured(missingTypePayload, "missing", true)
			extraBytes := retryRes.AllocedBytesPerOp() - baselineRes.AllocedBytesPerOp()
			if extraBytes > maxRetryExtraBytes {
				t.Fatalf("%s write retry allocated %d extra B/op over baseline (retry=%d B/op, baseline=%d B/op), want <= %d B/op",
					mode, extraBytes, retryRes.AllocedBytesPerOp(), baselineRes.AllocedBytesPerOp(), maxRetryExtraBytes)
			}

			framedPayload := makeCodexWSLargeImagePayload(true, imageBytes)
			framedRetryRes := runMeasured(framedPayload, "framed", true)
			if framedRetryRes.AllocedBytesPerOp() > maxFramedRetryTotalBytes {
				t.Fatalf("%s already-framed write retry allocated %d B/op, want <= %d B/op",
					mode, framedRetryRes.AllocedBytesPerOp(), maxFramedRetryTotalBytes)
			}
		})
	}
}

func BenchmarkFrameCodexWebsocketRequestBody(b *testing.B) {
	for _, withType := range []bool{true, false} {
		for _, calls := range []int{1, 2} {
			b.Run(strconv.FormatBool(withType)+"/"+strconv.Itoa(calls), func(b *testing.B) {
				body := makeCodexWSLargeImagePayload(withType, 8<<20)
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					for j := 0; j < calls; j++ {
						benchmarkFrameCodexWebsocketOutput = frameCodexWebsocketRequestBody(body)
					}
				}
			})
		}
	}
}
