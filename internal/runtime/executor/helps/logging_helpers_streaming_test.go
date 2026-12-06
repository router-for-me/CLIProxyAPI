package helps

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
)

func TestAppendChunkToAttempt_CoalescesSeparatorAndData(t *testing.T) {
	attempt := &upstreamAttempt{
		headersWritten: true,
		bodyStarted:    true,
	}

	var writes []string
	write := func(payload []byte) bool {
		writes = append(writes, string(payload))
		return true
	}

	appendChunkToAttempt(attempt, []byte("event: response.created"), write)
	appendChunkToAttempt(attempt, []byte(`data: {"type":"response.created"}`), write)
	appendChunkToAttempt(attempt, []byte(`data: {"type":"response.output_text.delta"}`), write)
	appendChunkToAttempt(attempt, []byte("event: response.completed"), write)
	appendChunkToAttempt(attempt, []byte(`data: {"type":"response.completed"}`), write)
	appendChunkToAttempt(attempt, []byte("plain-chunk"), write)

	wantWrites := []string{
		"event: response.created",
		"\ndata: {\"type\":\"response.created\"}",
		"\n\ndata: {\"type\":\"response.output_text.delta\"}",
		"\n\nevent: response.completed",
		"\ndata: {\"type\":\"response.completed\"}",
		"\n\nplain-chunk",
	}
	if len(writes) != len(wantWrites) {
		t.Fatalf("write call count = %d, want %d (writes=%q)", len(writes), len(wantWrites), writes)
	}
	for i := range wantWrites {
		if writes[i] != wantWrites[i] {
			t.Fatalf("write[%d] = %q, want %q", i, writes[i], wantWrites[i])
		}
	}
}

func TestAppendChunkToAttempt_EarlyExitAndCallerSliceImmutability(t *testing.T) {
	t.Run("write returning false exits early without mutating attempt state", func(t *testing.T) {
		attempt := &upstreamAttempt{
			headersWritten: true,
			bodyStarted:    true,
		}

		var failedCalls []string
		failWrite := func(payload []byte) bool {
			failedCalls = append(failedCalls, string(payload))
			return false
		}

		appendChunkToAttempt(attempt, []byte("event: first"), failWrite)
		if attempt.bodyHasContent || attempt.prevWasSSEEvent {
			t.Fatalf("state mutated on failed first write: bodyHasContent=%v prevWasSSEEvent=%v",
				attempt.bodyHasContent, attempt.prevWasSSEEvent)
		}
		if len(failedCalls) != 1 || failedCalls[0] != "event: first" {
			t.Fatalf("failedCalls = %q, want [%q]", failedCalls, "event: first")
		}

		var writes []string
		okWrite := func(payload []byte) bool {
			writes = append(writes, string(payload))
			return true
		}

		appendChunkToAttempt(attempt, []byte("event: response.created"), okWrite)
		if !attempt.bodyHasContent || !attempt.prevWasSSEEvent {
			t.Fatalf("state not updated after first ok write: bodyHasContent=%v prevWasSSEEvent=%v",
				attempt.bodyHasContent, attempt.prevWasSSEEvent)
		}

		failedCalls = nil
		appendChunkToAttempt(attempt, []byte(`data: {"seq":1}`), failWrite)
		if len(failedCalls) != 1 || failedCalls[0] != "\ndata: {\"seq\":1}" {
			t.Fatalf("failedCalls on second chunk = %q, want [%q]", failedCalls, "\ndata: {\"seq\":1}")
		}
		if !attempt.bodyHasContent || !attempt.prevWasSSEEvent {
			t.Fatalf("state mutated on failed second write: bodyHasContent=%v prevWasSSEEvent=%v",
				attempt.bodyHasContent, attempt.prevWasSSEEvent)
		}

		// Subsequent ok write must still see prevWasSSEEvent=true and use single-newline separator.
		appendChunkToAttempt(attempt, []byte(`data: {"seq":2}`), okWrite)
		if len(writes) != 2 || writes[1] != "\ndata: {\"seq\":2}" {
			t.Fatalf("writes after recovery = %q, want second write %q", writes, "\ndata: {\"seq\":2}")
		}
		if attempt.prevWasSSEEvent {
			t.Fatal("prevWasSSEEvent = true after data chunk, want false")
		}
	})

	t.Run("coalescing does not mutate caller data backing array", func(t *testing.T) {
		attempt := &upstreamAttempt{
			headersWritten: true,
			bodyStarted:    true,
		}
		backing := []byte("data: {\"ok\":true}SENTINEL")
		data := backing[:len("data: {\"ok\":true}")]
		snapshotBacking := bytes.Clone(backing)

		var writes [][]byte
		write := func(payload []byte) bool {
			writes = append(writes, bytes.Clone(payload))
			// Mutate payload passed to callback to ensure it does not alias caller's backing array on combined write.
			if len(writes) > 1 {
				for i := range payload {
					payload[i] = 'X'
				}
			}
			return true
		}

		appendChunkToAttempt(attempt, []byte("event: delta"), write)
		appendChunkToAttempt(attempt, data, write)

		if !bytes.Equal(backing, snapshotBacking) {
			t.Fatalf("caller backing array mutated: got %q, want %q", string(backing), string(snapshotBacking))
		}
		if len(writes) != 2 || string(writes[1]) != "\ndata: {\"ok\":true}" {
			t.Fatalf("second write = %q, want %q", string(writes[1]), "\ndata: {\"ok\":true}")
		}
	})

	t.Run("oversized chunk skips combined copy and passes caller slice directly", func(t *testing.T) {
		attempt := &upstreamAttempt{
			headersWritten: true,
			bodyStarted:    true,
		}
		oversized := append([]byte("data: "), bytes.Repeat([]byte("A"), maxCoalescedAttemptChunkBytes+64)...)

		var (
			separators     []string
			passedDirectly bool
			writeCount     int
		)
		write := func(payload []byte) bool {
			writeCount++
			if len(payload) <= 2 {
				separators = append(separators, string(payload))
			}
			if len(payload) == len(oversized) && &payload[0] == &oversized[0] {
				passedDirectly = true
			}
			return true
		}

		appendChunkToAttempt(attempt, []byte("event: image_generation.partial_image"), write)
		appendChunkToAttempt(attempt, oversized, write)

		if writeCount != 3 {
			t.Fatalf("writeCount = %d, want 3 (event + separator + direct oversized slice)", writeCount)
		}
		if !passedDirectly {
			t.Fatal("expected oversized chunk slice to be passed directly without copying")
		}
		if len(separators) != 1 || separators[0] != "\n" {
			t.Fatalf("separators = %q, want [%q]", separators, "\n")
		}
		if attempt.prevWasSSEEvent {
			t.Fatal("prevWasSSEEvent = true after oversized data chunk, want false")
		}

		// A second oversized data chunk should use double-newline separator and still pass directly.
		passedDirectly = false
		appendChunkToAttempt(attempt, oversized, write)
		if !passedDirectly {
			t.Fatal("expected second oversized chunk slice to be passed directly without copying")
		}
		if len(separators) != 2 || separators[1] != "\n\n" {
			t.Fatalf("separators = %q, want second separator %q", separators, "\n\n")
		}
	})
}

func TestAppendAPIResponseChunk_FileBodySourceSSEFormattingAndNoTempExplosion(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("small SSE stream preserves newline rules with zero temp files", func(t *testing.T) {
		logsDir := t.TempDir()
		source, errSource := logging.NewFileBodySourceInDir(logsDir, "api-response")
		if errSource != nil {
			t.Fatalf("NewFileBodySourceInDir: %v", errSource)
		}
		defer func() {
			if errCleanup := source.Cleanup(); errCleanup != nil {
				t.Fatalf("Cleanup: %v", errCleanup)
			}
		}()

		ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ginCtx.Set(logging.APIResponseSourceContextKey, source)
		ctx := context.WithValue(context.Background(), "gin", ginCtx)
		cfg := &config.Config{SDKConfig: config.SDKConfig{RequestLog: true}}

		RecordAPIResponseMetadata(ctx, cfg, http.StatusOK, http.Header{"Content-Type": {"text/event-stream"}})
		AppendAPIResponseChunk(ctx, cfg, []byte("event: response.created"))
		AppendAPIResponseChunk(ctx, cfg, []byte(`data: {"type":"response.created"}`))
		AppendAPIResponseChunk(ctx, cfg, []byte(`data: {"type":"response.output_text.delta","delta":"hello"}`))
		AppendAPIResponseChunk(ctx, cfg, []byte("event: response.completed"))
		AppendAPIResponseChunk(ctx, cfg, []byte(`data: {"type":"response.completed"}`))

		if !source.HasPayload() {
			t.Fatal("HasPayload() = false, want true")
		}
		if paths := source.Paths(); len(paths) != 0 {
			t.Fatalf("len(Paths()) = %d, want 0 for small stream", len(paths))
		}
		entries, errRead := os.ReadDir(logsDir)
		if errRead != nil {
			t.Fatalf("ReadDir: %v", errRead)
		}
		if len(entries) != 0 {
			t.Fatalf("expected zero temp entries in logsDir, got %d", len(entries))
		}

		raw, errBytes := source.Bytes()
		if errBytes != nil {
			t.Fatalf("Bytes(): %v", errBytes)
		}
		got := string(raw)
		wantBody := "Body:\n" +
			"event: response.created\n" +
			"data: {\"type\":\"response.created\"}\n\n" +
			"data: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\n" +
			"event: response.completed\n" +
			"data: {\"type\":\"response.completed\"}"
		if !strings.Contains(got, wantBody) {
			t.Fatalf("formatted API response missing expected SSE body:\nwant substring:\n%s\ngot:\n%s", wantBody, got)
		}
	})

	t.Run("large SSE stream via stream logger creates single part file", func(t *testing.T) {
		logsDir := t.TempDir()
		source, errSource := logging.NewFileBodySourceInDir(logsDir, "api-response-large")
		if errSource != nil {
			t.Fatalf("NewFileBodySourceInDir: %v", errSource)
		}

		ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ginCtx.Set(logging.APIResponseSourceContextKey, source)
		ctx := context.WithValue(context.Background(), "gin", ginCtx)
		cfg := &config.Config{SDKConfig: config.SDKConfig{RequestLog: true}}

		RecordAPIResponseMetadata(ctx, cfg, http.StatusOK, http.Header{"Content-Type": {"text/event-stream"}})
		streamLogger := BindAPIResponseStreamLogger(ctx, cfg)
		if streamLogger == nil {
			t.Fatal("BindAPIResponseStreamLogger returned nil")
		}

		const eventPairs = 2000
		for i := range eventPairs {
			streamLogger.AppendChunk([]byte(fmt.Sprintf("event: delta_%04d", i)))
			streamLogger.AppendChunk([]byte(fmt.Sprintf(`data: {"seq":%04d,"text":"streaming-payload-padding-0123456789"}`, i)))
		}

		if paths := source.Paths(); len(paths) != 1 {
			t.Fatalf("len(Paths()) = %d, want 1", len(paths))
		}
		raw, errBytes := source.Bytes()
		if errBytes != nil {
			t.Fatalf("Bytes(): %v", errBytes)
		}
		text := string(raw)
		firstPair := "Body:\nevent: delta_0000\ndata: {\"seq\":0000,\"text\":\"streaming-payload-padding-0123456789\"}"
		midPair := "\n\nevent: delta_1000\ndata: {\"seq\":1000,\"text\":\"streaming-payload-padding-0123456789\"}"
		lastPair := "\n\nevent: delta_1999\ndata: {\"seq\":1999,\"text\":\"streaming-payload-padding-0123456789\"}"
		for _, want := range []string{firstPair, midPair, lastPair} {
			if !strings.Contains(text, want) {
				t.Fatalf("large SSE output missing %q", want)
			}
		}

		if errCleanup := source.Cleanup(); errCleanup != nil {
			t.Fatalf("Cleanup(): %v", errCleanup)
		}
		entries, errRead := os.ReadDir(logsDir)
		if errRead != nil {
			t.Fatalf("ReadDir: %v", errRead)
		}
		if len(entries) != 0 {
			t.Fatalf("expected empty logsDir after Cleanup, got %d entries", len(entries))
		}
	})
}

func TestAppendAPIWebsocketTimeline_FileBodySourceFormatAndNoTempExplosion(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("mixed websocket events keep exact formatting without disk spill", func(t *testing.T) {
		logsDir := t.TempDir()
		source, errSource := logging.NewFileBodySourceInDir(logsDir, "api-ws-small")
		if errSource != nil {
			t.Fatalf("NewFileBodySourceInDir: %v", errSource)
		}
		defer func() {
			if errCleanup := source.Cleanup(); errCleanup != nil {
				t.Fatalf("Cleanup: %v", errCleanup)
			}
		}()

		ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ginCtx.Set(logging.APIWebsocketTimelineSourceContextKey, source)
		ctx := context.WithValue(context.Background(), "gin", ginCtx)
		cfg := &config.Config{SDKConfig: config.SDKConfig{RequestLog: true}}

		RecordAPIWebsocketRequest(ctx, cfg, UpstreamRequestLog{
			URL:  "wss://api.example.com/v1/responses",
			Body: []byte(`{"type":"response.create"}`),
		})
		RecordAPIWebsocketHandshake(ctx, cfg, http.StatusSwitchingProtocols, http.Header{"Upgrade": {"websocket"}})
		AppendAPIWebsocketResponse(ctx, cfg, []byte(`{"type":"response.created"}`))
		RecordAPIWebsocketError(ctx, cfg, "read", errors.New("unexpected EOF"))

		if !source.HasPayload() {
			t.Fatal("HasPayload() = false, want true")
		}
		if paths := source.Paths(); len(paths) != 0 {
			t.Fatalf("len(Paths()) = %d, want 0", len(paths))
		}
		entries, errRead := os.ReadDir(logsDir)
		if errRead != nil {
			t.Fatalf("ReadDir: %v", errRead)
		}
		if len(entries) != 0 {
			t.Fatalf("expected zero temp dirs in logsDir, got %d", len(entries))
		}

		raw, errBytes := source.Bytes()
		if errBytes != nil {
			t.Fatalf("Bytes(): %v", errBytes)
		}
		text := string(raw)
		for _, want := range []string{
			"Event: api.websocket.request",
			"Event: api.websocket.handshake",
			"Status: 101",
			"Event: api.websocket.response",
			`{"type":"response.created"}`,
			"Event: api.websocket.error",
			"Stage: read",
			"Error: unexpected EOF",
		} {
			if !strings.Contains(text, want) {
				t.Fatalf("websocket timeline missing %q:\n%s", want, text)
			}
		}
		if !strings.HasSuffix(text, "\n") {
			t.Fatalf("expected trailing newline in timeline, got %q", text)
		}
	})

	t.Run("1000 websocket timeline frames match AppendPart byte-for-byte with at most one file", func(t *testing.T) {
		entryDir := t.TempDir()
		partDir := t.TempDir()

		timelineSource, errTimeline := logging.NewFileBodySourceInDir(entryDir, "api-ws-large")
		if errTimeline != nil {
			t.Fatalf("NewFileBodySourceInDir(timeline): %v", errTimeline)
		}
		referenceSource, errReference := logging.NewFileBodySourceInDir(partDir, "api-ws-ref")
		if errReference != nil {
			t.Fatalf("NewFileBodySourceInDir(reference): %v", errReference)
		}

		ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ginCtx.Set(logging.APIWebsocketTimelineSourceContextKey, timelineSource)

		for i := range 1000 {
			entry := []byte(fmt.Sprintf(
				"Timestamp: 2026-12-03T12:00:%02dZ\nEvent: api.websocket.response\n{\"seq\":%04d,\"delta\":\"websocket-frame-payload-0123456789\"}\n",
				i%60, i,
			))
			appendAPIWebsocketTimeline(ginCtx, entry)
			if errPart := referenceSource.AppendPart(entry); errPart != nil {
				t.Fatalf("referenceSource.AppendPart(%d): %v", i, errPart)
			}
		}

		if paths := timelineSource.Paths(); len(paths) > 1 {
			t.Fatalf("timelineSource len(Paths()) = %d, want <= 1", len(paths))
		}

		got, errGot := timelineSource.Bytes()
		if errGot != nil {
			t.Fatalf("timelineSource.Bytes(): %v", errGot)
		}
		want, errWant := referenceSource.Bytes()
		if errWant != nil {
			t.Fatalf("referenceSource.Bytes(): %v", errWant)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("appendAPIWebsocketTimeline output differs from AppendPart baseline (got=%d bytes, want=%d bytes)", len(got), len(want))
		}

		if errCleanup := timelineSource.Cleanup(); errCleanup != nil {
			t.Fatalf("timelineSource.Cleanup(): %v", errCleanup)
		}
		if errCleanup := referenceSource.Cleanup(); errCleanup != nil {
			t.Fatalf("referenceSource.Cleanup(): %v", errCleanup)
		}

		entries, errRead := os.ReadDir(entryDir)
		if errRead != nil {
			t.Fatalf("ReadDir(entryDir): %v", errRead)
		}
		if len(entries) != 0 {
			t.Fatalf("expected empty entryDir after Cleanup, got %d entries", len(entries))
		}
	})
}
