package middleware

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
)

func extractRequestInfoTimestampFromLog(t *testing.T, logText string) string {
	t.Helper()

	const startMarker = "=== REQUEST INFO ===\n"
	startIdx := strings.Index(logText, startMarker)
	if startIdx < 0 {
		t.Fatalf("log missing %q:\n%s", startMarker, logText)
	}
	section := logText[startIdx+len(startMarker):]
	if endIdx := strings.Index(section, "\n=== "); endIdx >= 0 {
		section = section[:endIdx]
	}

	for _, line := range strings.Split(section, "\n") {
		if strings.HasPrefix(line, "Timestamp: ") {
			return strings.TrimSpace(strings.TrimPrefix(line, "Timestamp: "))
		}
	}
	t.Fatalf("REQUEST INFO section missing Timestamp line:\n%s", section)
	return ""
}

func readSingleMiddlewareLogFile(t *testing.T, logsDir string) string {
	t.Helper()

	entries, errRead := os.ReadDir(logsDir)
	if errRead != nil {
		t.Fatalf("ReadDir(%s): %v", logsDir, errRead)
	}
	var logFiles []string
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".log") {
			continue
		}
		logFiles = append(logFiles, filepath.Join(logsDir, entry.Name()))
	}
	if len(logFiles) != 1 {
		t.Fatalf("expected 1 log file in %s, got %d: %v", logsDir, len(logFiles), logFiles)
	}
	raw, errFile := os.ReadFile(logFiles[0])
	if errFile != nil {
		t.Fatalf("ReadFile(%s): %v", logFiles[0], errFile)
	}
	return string(raw)
}

// legacyRequestLoggerDecorator implements logging.RequestLogger by wrapping FileRequestLogger.
type legacyRequestLoggerDecorator struct {
	underlying     *logging.FileRequestLogger
	streamingCalls int
}

func (l *legacyRequestLoggerDecorator) LogRequest(url, method string, requestHeaders map[string][]string, body []byte, statusCode int, responseHeaders map[string][]string, response, websocketTimeline, apiRequest, apiResponse, apiWebsocketTimeline []byte, apiResponseErrors []*interfaces.ErrorMessage, requestID string, requestTimestamp, apiResponseTimestamp time.Time) error {
	return l.underlying.LogRequest(url, method, requestHeaders, body, statusCode, responseHeaders, response, websocketTimeline, apiRequest, apiResponse, apiWebsocketTimeline, apiResponseErrors, requestID, requestTimestamp, apiResponseTimestamp)
}

func (l *legacyRequestLoggerDecorator) LogStreamingRequest(url, method string, headers map[string][]string, body []byte, requestID string) (logging.StreamingLogWriter, error) {
	l.streamingCalls++
	return l.underlying.LogStreamingRequest(url, method, headers, body, requestID)
}

func (l *legacyRequestLoggerDecorator) IsEnabled() bool {
	return l.underlying.IsEnabled()
}

// embeddedFileRequestLoggerDecorator anonymously embeds *logging.FileRequestLogger
// and overrides LogStreamingRequest (for example, to redact request data).
type embeddedFileRequestLoggerDecorator struct {
	*logging.FileRequestLogger
	streamingCalls int
	redactedURL    string
	redactedBody   []byte
}

func (l *embeddedFileRequestLoggerDecorator) LogStreamingRequest(_ string, method string, headers map[string][]string, _ []byte, requestID string) (logging.StreamingLogWriter, error) {
	l.streamingCalls++
	return l.FileRequestLogger.LogStreamingRequest(l.redactedURL, method, headers, l.redactedBody, requestID)
}

type orderRecordingStreamingWriter struct {
	mu               sync.Mutex
	events           []string
	requestTimestamp time.Time
}

func (w *orderRecordingStreamingWriter) SetRequestTimestamp(ts time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.requestTimestamp = ts
	w.events = append(w.events, "set_request_timestamp")
}

func (w *orderRecordingStreamingWriter) WriteChunkAsync(_ []byte) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.events = append(w.events, "write_chunk")
}

func (w *orderRecordingStreamingWriter) WriteStatus(_ int, _ map[string][]string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.events = append(w.events, "write_status")
	return nil
}

func (w *orderRecordingStreamingWriter) WriteAPIRequest(_ []byte) error           { return nil }
func (w *orderRecordingStreamingWriter) WriteAPIResponse(_ []byte) error          { return nil }
func (w *orderRecordingStreamingWriter) WriteAPIWebsocketTimeline(_ []byte) error { return nil }
func (w *orderRecordingStreamingWriter) WriteAPIResponseErrors(_ []*interfaces.ErrorMessage) error {
	return nil
}
func (w *orderRecordingStreamingWriter) SetFirstChunkTimestamp(_ time.Time) {}

func (w *orderRecordingStreamingWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.events = append(w.events, "close")
	return nil
}

type legacyMockStreamingLogger struct {
	writer logging.StreamingLogWriter
}

func (l *legacyMockStreamingLogger) LogRequest(string, string, map[string][]string, []byte, int, map[string][]string, []byte, []byte, []byte, []byte, []byte, []*interfaces.ErrorMessage, string, time.Time, time.Time) error {
	return nil
}

func (l *legacyMockStreamingLogger) LogStreamingRequest(string, string, map[string][]string, []byte, string) (logging.StreamingLogWriter, error) {
	return l.writer, nil
}

func (l *legacyMockStreamingLogger) IsEnabled() bool { return true }

func TestResponseWriterWrapper_StreamingPreservesInboundRequestTimestamp_LocalFile(t *testing.T) {
	gin.SetMode(gin.TestMode)

	logsDir := t.TempDir()
	logger := logging.NewFileRequestLogger(true, logsDir, "", 0)
	inboundTS := time.Date(2025, time.February, 3, 4, 5, 6, 789012345, time.UTC)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	wrapper := NewResponseWriterWrapper(c.Writer, logger, &RequestInfo{
		URL:       "/v1/chat/completions",
		Method:    http.MethodPost,
		Headers:   map[string][]string{"Content-Type": {"application/json"}},
		Body:      []byte(`{"model":"gpt-5","stream":true}`),
		RequestID: "mw-stream-ts-local",
		Timestamp: inboundTS,
	})
	wrapper.ginContext = c
	c.Writer = wrapper

	wrapper.Header().Set("Content-Type", "text/event-stream")
	wrapper.WriteHeader(http.StatusOK)
	if _, errWrite := wrapper.Write([]byte("data: {\"delta\":\"hello\"}\n\n")); errWrite != nil {
		t.Fatalf("Write error: %v", errWrite)
	}
	if errFinalize := wrapper.Finalize(c); errFinalize != nil {
		t.Fatalf("Finalize error: %v", errFinalize)
	}

	logContent := readSingleMiddlewareLogFile(t, logsDir)
	gotTS := extractRequestInfoTimestampFromLog(t, logContent)
	wantTS := inboundTS.Format(time.RFC3339Nano)
	if gotTS != wantTS {
		t.Fatalf("REQUEST INFO Timestamp = %q, want %q\nfull log:\n%s", gotTS, wantTS, logContent)
	}
}

func TestResponseWriterWrapper_StreamingFallbackLoggerPreservesInboundTimestamp(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("legacy RequestLogger decorator wrapping FileRequestLogger", func(t *testing.T) {
		logsDir := t.TempDir()
		underlying := logging.NewFileRequestLogger(true, logsDir, "", 0)
		decorator := &legacyRequestLoggerDecorator{underlying: underlying}

		inboundTS := time.Date(2025, time.January, 2, 3, 4, 5, 678901234, time.UTC)

		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)

		wrapper := NewResponseWriterWrapper(c.Writer, decorator, &RequestInfo{
			URL:       "/v1/responses",
			Method:    http.MethodPost,
			Headers:   map[string][]string{"Content-Type": {"application/json"}},
			Body:      []byte(`{"stream":true}`),
			RequestID: "mw-stream-ts-fallback",
			Timestamp: inboundTS,
		})
		wrapper.ginContext = c
		c.Writer = wrapper

		wrapper.Header().Set("Content-Type", "text/event-stream")
		wrapper.WriteHeader(http.StatusOK)
		if _, errWrite := wrapper.Write([]byte("data: fallback\n\n")); errWrite != nil {
			t.Fatalf("Write error: %v", errWrite)
		}
		if errFinalize := wrapper.Finalize(c); errFinalize != nil {
			t.Fatalf("Finalize error: %v", errFinalize)
		}

		if decorator.streamingCalls != 1 {
			t.Fatalf("decorator.streamingCalls = %d, want 1", decorator.streamingCalls)
		}

		logContent := readSingleMiddlewareLogFile(t, logsDir)
		gotTS := extractRequestInfoTimestampFromLog(t, logContent)
		wantTS := inboundTS.Format(time.RFC3339Nano)
		if gotTS != wantTS {
			t.Fatalf("REQUEST INFO Timestamp = %q, want %q\nfull log:\n%s", gotTS, wantTS, logContent)
		}
	})

	t.Run("embedded FileRequestLogger decorator preserves LogStreamingRequest override and inbound timestamp", func(t *testing.T) {
		logsDir := t.TempDir()
		underlying := logging.NewFileRequestLogger(true, logsDir, "", 0)
		decorator := &embeddedFileRequestLoggerDecorator{
			FileRequestLogger: underlying,
			redactedURL:       "/v1/responses?redacted=1",
			redactedBody:      []byte(`{"redacted":true}`),
		}

		inboundTS := time.Date(2025, time.July, 8, 9, 10, 11, 222333444, time.UTC)

		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses?secret=raw", nil)

		wrapper := NewResponseWriterWrapper(c.Writer, decorator, &RequestInfo{
			URL:       "/v1/responses?secret=raw",
			Method:    http.MethodPost,
			Headers:   map[string][]string{"Content-Type": {"application/json"}},
			Body:      []byte(`{"secret":"must-be-redacted"}`),
			RequestID: "mw-stream-ts-embedded",
			Timestamp: inboundTS,
		})
		wrapper.ginContext = c
		c.Writer = wrapper

		wrapper.Header().Set("Content-Type", "text/event-stream")
		wrapper.WriteHeader(http.StatusOK)
		if _, errWrite := wrapper.Write([]byte("data: embedded\n\n")); errWrite != nil {
			t.Fatalf("Write error: %v", errWrite)
		}
		if errFinalize := wrapper.Finalize(c); errFinalize != nil {
			t.Fatalf("Finalize error: %v", errFinalize)
		}

		if decorator.streamingCalls != 1 {
			t.Fatalf("embedded decorator.streamingCalls = %d, want 1", decorator.streamingCalls)
		}

		logContent := readSingleMiddlewareLogFile(t, logsDir)
		if !strings.Contains(logContent, "URL: /v1/responses?redacted=1") {
			t.Fatalf("expected redacted URL from embedded override in log:\n%s", logContent)
		}
		if !strings.Contains(logContent, `{"redacted":true}`) || strings.Contains(logContent, "must-be-redacted") {
			t.Fatalf("expected redacted body from embedded override in log:\n%s", logContent)
		}
		gotTS := extractRequestInfoTimestampFromLog(t, logContent)
		wantTS := inboundTS.Format(time.RFC3339Nano)
		if gotTS != wantTS {
			t.Fatalf("REQUEST INFO Timestamp = %q, want %q\nfull log:\n%s", gotTS, wantTS, logContent)
		}
	})

	t.Run("fallback invokes SetRequestTimestamp before status and chunks", func(t *testing.T) {
		inboundTS := time.Date(2025, time.May, 6, 7, 8, 9, 111222333, time.UTC)
		writer := &orderRecordingStreamingWriter{}
		logger := &legacyMockStreamingLogger{writer: writer}

		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)

		wrapper := NewResponseWriterWrapper(c.Writer, logger, &RequestInfo{
			URL:       "/v1/responses",
			Method:    http.MethodPost,
			RequestID: "mw-stream-order",
			Timestamp: inboundTS,
		})
		wrapper.ginContext = c
		c.Writer = wrapper

		wrapper.Header().Set("Content-Type", "text/event-stream")
		wrapper.WriteHeader(http.StatusOK)
		if _, errWrite := wrapper.Write([]byte("data: chunk\n\n")); errWrite != nil {
			t.Fatalf("Write error: %v", errWrite)
		}
		if errFinalize := wrapper.Finalize(c); errFinalize != nil {
			t.Fatalf("Finalize error: %v", errFinalize)
		}

		writer.mu.Lock()
		defer writer.mu.Unlock()
		if !writer.requestTimestamp.Equal(inboundTS) {
			t.Fatalf("requestTimestamp = %v, want %v", writer.requestTimestamp, inboundTS)
		}
		if len(writer.events) == 0 || writer.events[0] != "set_request_timestamp" {
			t.Fatalf("expected set_request_timestamp first, got events=%v", writer.events)
		}
	})

	t.Run("fallback skips SetRequestTimestamp when RequestInfo.Timestamp is zero", func(t *testing.T) {
		writer := &orderRecordingStreamingWriter{}
		logger := &legacyMockStreamingLogger{writer: writer}

		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)

		wrapper := NewResponseWriterWrapper(c.Writer, logger, &RequestInfo{
			URL:       "/v1/responses",
			Method:    http.MethodPost,
			RequestID: "mw-stream-zero-skip",
			Timestamp: time.Time{},
		})
		wrapper.ginContext = c
		c.Writer = wrapper

		wrapper.Header().Set("Content-Type", "text/event-stream")
		wrapper.WriteHeader(http.StatusOK)
		if errFinalize := wrapper.Finalize(c); errFinalize != nil {
			t.Fatalf("Finalize error: %v", errFinalize)
		}

		writer.mu.Lock()
		defer writer.mu.Unlock()
		if !writer.requestTimestamp.IsZero() {
			t.Fatalf("expected requestTimestamp not to be set, got %v", writer.requestTimestamp)
		}
		for _, ev := range writer.events {
			if ev == "set_request_timestamp" {
				t.Fatalf("unexpected set_request_timestamp call for zero timestamp: %v", writer.events)
			}
		}
	})
}

func TestResponseWriterWrapper_StreamingZeroInboundTimestampFallsBackToNow(t *testing.T) {
	gin.SetMode(gin.TestMode)

	logsDir := t.TempDir()
	logger := logging.NewFileRequestLogger(true, logsDir, "", 0)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	wrapper := NewResponseWriterWrapper(c.Writer, logger, &RequestInfo{
		URL:       "/v1/chat/completions",
		Method:    http.MethodPost,
		Headers:   map[string][]string{"Content-Type": {"application/json"}},
		Body:      []byte(`{"stream":true}`),
		RequestID: "mw-stream-zero-now",
		Timestamp: time.Time{},
	})
	wrapper.ginContext = c
	c.Writer = wrapper

	before := time.Now()
	wrapper.Header().Set("Content-Type", "text/event-stream")
	wrapper.WriteHeader(http.StatusOK)
	after := time.Now()

	if _, errWrite := wrapper.Write([]byte("data: ok\n\n")); errWrite != nil {
		t.Fatalf("Write error: %v", errWrite)
	}
	if errFinalize := wrapper.Finalize(c); errFinalize != nil {
		t.Fatalf("Finalize error: %v", errFinalize)
	}

	gotTS := extractRequestInfoTimestampFromLog(t, readSingleMiddlewareLogFile(t, logsDir))
	parsed, errParse := time.Parse(time.RFC3339Nano, gotTS)
	if errParse != nil {
		t.Fatalf("Parse(%q): %v", gotTS, errParse)
	}
	if parsed.IsZero() || parsed.Before(before.Add(-time.Second)) || parsed.After(after.Add(time.Second)) {
		t.Fatalf("fallback timestamp %s outside expected range [%s, %s]", parsed.Format(time.RFC3339Nano), before.Format(time.RFC3339Nano), after.Format(time.RFC3339Nano))
	}
}

func TestResponseWriterWrapper_StreamingNilGuards(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("nil requestInfo does not panic on streaming WriteHeader", func(t *testing.T) {
		logger := logging.NewFileRequestLogger(true, t.TempDir(), "", 0)
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)

		wrapper := NewResponseWriterWrapper(c.Writer, logger, nil)
		wrapper.ginContext = c
		c.Writer = wrapper

		wrapper.Header().Set("Content-Type", "text/event-stream")
		wrapper.WriteHeader(http.StatusOK)
		if _, errWrite := wrapper.Write([]byte("data: ok\n\n")); errWrite != nil {
			t.Fatalf("Write error: %v", errWrite)
		}
		if errFinalize := wrapper.Finalize(c); errFinalize != nil {
			t.Fatalf("Finalize error: %v", errFinalize)
		}
	})

	t.Run("nil streamWriter return does not panic on streaming WriteHeader", func(t *testing.T) {
		logger := &legacyMockStreamingLogger{writer: nil}
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)

		wrapper := NewResponseWriterWrapper(c.Writer, logger, &RequestInfo{
			URL:       "/v1/responses",
			Method:    http.MethodPost,
			RequestID: "mw-nil-writer",
			Timestamp: time.Date(2025, time.June, 1, 0, 0, 0, 0, time.UTC),
		})
		wrapper.ginContext = c
		c.Writer = wrapper

		wrapper.Header().Set("Content-Type", "text/event-stream")
		wrapper.WriteHeader(http.StatusOK)
		if _, errWrite := wrapper.Write([]byte("data: ok\n\n")); errWrite != nil {
			t.Fatalf("Write error: %v", errWrite)
		}
		if errFinalize := wrapper.Finalize(c); errFinalize != nil {
			t.Fatalf("Finalize error: %v", errFinalize)
		}
	})
}
