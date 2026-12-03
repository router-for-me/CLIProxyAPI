package logging

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
)

func extractRequestInfoTimestamp(t *testing.T, logText string) string {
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

func readSingleLogFile(t *testing.T, logsDir string) string {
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

func assertTimestampNearNow(t *testing.T, tsStr string, before, after time.Time) {
	t.Helper()

	parsed, errParse := time.Parse(time.RFC3339Nano, tsStr)
	if errParse != nil {
		t.Fatalf("Parse(%q): %v", tsStr, errParse)
	}
	if parsed.IsZero() {
		t.Fatalf("expected non-zero timestamp, got %q", tsStr)
	}
	if parsed.Before(before.Add(-time.Second)) || parsed.After(after.Add(time.Second)) {
		t.Fatalf("timestamp %s outside expected range [%s, %s]", parsed.Format(time.RFC3339Nano), before.Format(time.RFC3339Nano), after.Format(time.RFC3339Nano))
	}
}

func TestFileRequestLogger_LogStreamingRequestWithTimestamp_LocalFile(t *testing.T) {
	logsDir := t.TempDir()
	logger := NewFileRequestLogger(true, logsDir, "", 0)

	inboundTS := time.Date(2025, time.March, 14, 15, 9, 26, 535897932, time.UTC)
	firstChunkTS := inboundTS.Add(4 * time.Second)

	writer, errLog := logger.LogStreamingRequestWithTimestamp(
		"/v1/chat/completions",
		http.MethodPost,
		map[string][]string{"Content-Type": {"application/json"}},
		[]byte(`{"model":"gpt-5","stream":true}`),
		"stream-ts-local",
		inboundTS,
	)
	if errLog != nil {
		t.Fatalf("LogStreamingRequestWithTimestamp error: %v", errLog)
	}

	if errStatus := writer.WriteStatus(http.StatusOK, map[string][]string{"Content-Type": {"text/event-stream"}}); errStatus != nil {
		t.Fatalf("WriteStatus error: %v", errStatus)
	}
	writer.WriteChunkAsync([]byte("data: hello\n\n"))
	writer.SetFirstChunkTimestamp(firstChunkTS)
	if errResp := writer.WriteAPIResponse([]byte("upstream-chunk")); errResp != nil {
		t.Fatalf("WriteAPIResponse error: %v", errResp)
	}
	if errClose := writer.Close(); errClose != nil {
		t.Fatalf("Close error: %v", errClose)
	}

	logContent := readSingleLogFile(t, logsDir)
	gotTS := extractRequestInfoTimestamp(t, logContent)
	wantTS := inboundTS.Format(time.RFC3339Nano)
	if gotTS != wantTS {
		t.Fatalf("REQUEST INFO Timestamp = %q, want %q\nfull log:\n%s", gotTS, wantTS, logContent)
	}
	if !strings.Contains(logContent, "Timestamp: "+firstChunkTS.Format(time.RFC3339Nano)) {
		t.Fatalf("API RESPONSE Timestamp missing %q:\n%s", firstChunkTS.Format(time.RFC3339Nano), logContent)
	}
}

func TestFileRequestLogger_LogStreamingRequestWithTimestamp_Home(t *testing.T) {
	original := currentHomeRequestLogClient
	defer func() {
		currentHomeRequestLogClient = original
	}()

	stub := &stubHomeRequestLogClient{heartbeatOK: true}
	currentHomeRequestLogClient = func() homeRequestLogClient {
		return stub
	}

	logger := NewFileRequestLogger(true, t.TempDir(), "", 0)
	logger.SetHomeEnabled(true)

	inboundTS := time.Date(2025, time.March, 14, 15, 9, 26, 123456789, time.UTC)
	firstChunkTS := inboundTS.Add(3 * time.Second)

	writer, errLog := logger.LogStreamingRequestWithTimestamp(
		"/v1/responses",
		http.MethodPost,
		map[string][]string{"Content-Type": {"application/json"}},
		[]byte(`{"input":"hello","stream":true}`),
		"stream-ts-home",
		inboundTS,
	)
	if errLog != nil {
		t.Fatalf("LogStreamingRequestWithTimestamp error: %v", errLog)
	}

	if errStatus := writer.WriteStatus(http.StatusOK, map[string][]string{"Content-Type": {"text/event-stream"}}); errStatus != nil {
		t.Fatalf("WriteStatus error: %v", errStatus)
	}
	writer.WriteChunkAsync([]byte("data: ok\n\n"))
	writer.SetFirstChunkTimestamp(firstChunkTS)
	if errResp := writer.WriteAPIResponse([]byte("upstream-home-chunk")); errResp != nil {
		t.Fatalf("WriteAPIResponse error: %v", errResp)
	}
	if errClose := writer.Close(); errClose != nil {
		t.Fatalf("Close error: %v", errClose)
	}

	if len(stub.pushed) != 1 {
		t.Fatalf("home pushed records = %d, want 1", len(stub.pushed))
	}
	var got homeRequestLogPayload
	if errUnmarshal := json.Unmarshal(stub.pushed[0], &got); errUnmarshal != nil {
		t.Fatalf("unmarshal payload: %v", errUnmarshal)
	}

	gotTS := extractRequestInfoTimestamp(t, got.RequestLog)
	wantTS := inboundTS.Format(time.RFC3339Nano)
	if gotTS != wantTS {
		t.Fatalf("home REQUEST INFO Timestamp = %q, want %q\nfull log:\n%s", gotTS, wantTS, got.RequestLog)
	}
	if !strings.Contains(got.RequestLog, "Timestamp: "+firstChunkTS.Format(time.RFC3339Nano)) {
		t.Fatalf("home API RESPONSE Timestamp missing %q:\n%s", firstChunkTS.Format(time.RFC3339Nano), got.RequestLog)
	}
}

func TestStreamingLogWriter_SetRequestTimestamp(t *testing.T) {
	inboundTS := time.Date(2025, time.April, 20, 8, 30, 0, 987654321, time.UTC)
	wantTS := inboundTS.Format(time.RFC3339Nano)

	t.Run("local file writer overrides timestamp and ignores zero", func(t *testing.T) {
		logsDir := t.TempDir()
		logger := NewFileRequestLogger(true, logsDir, "", 0)

		writer, errLog := logger.LogStreamingRequest(
			"/v1/chat/completions",
			http.MethodPost,
			map[string][]string{"Content-Type": {"application/json"}},
			[]byte(`{"stream":true}`),
			"stream-setter-local",
		)
		if errLog != nil {
			t.Fatalf("LogStreamingRequest error: %v", errLog)
		}

		setter, ok := writer.(interface{ SetRequestTimestamp(time.Time) })
		if !ok {
			t.Fatalf("writer %T does not implement SetRequestTimestamp", writer)
		}
		setter.SetRequestTimestamp(inboundTS)
		setter.SetRequestTimestamp(time.Time{})

		if errStatus := writer.WriteStatus(http.StatusOK, map[string][]string{"Content-Type": {"text/event-stream"}}); errStatus != nil {
			t.Fatalf("WriteStatus error: %v", errStatus)
		}
		writer.WriteChunkAsync([]byte("data: ok\n\n"))
		if errClose := writer.Close(); errClose != nil {
			t.Fatalf("Close error: %v", errClose)
		}

		gotTS := extractRequestInfoTimestamp(t, readSingleLogFile(t, logsDir))
		if gotTS != wantTS {
			t.Fatalf("REQUEST INFO Timestamp = %q, want %q", gotTS, wantTS)
		}
	})

	t.Run("home writer overrides timestamp and ignores zero", func(t *testing.T) {
		original := currentHomeRequestLogClient
		defer func() {
			currentHomeRequestLogClient = original
		}()

		stub := &stubHomeRequestLogClient{heartbeatOK: true}
		currentHomeRequestLogClient = func() homeRequestLogClient {
			return stub
		}

		logger := NewFileRequestLogger(true, t.TempDir(), "", 0)
		logger.SetHomeEnabled(true)

		writer, errLog := logger.LogStreamingRequest(
			"/v1/responses",
			http.MethodPost,
			map[string][]string{"Content-Type": {"application/json"}},
			[]byte(`{"stream":true}`),
			"stream-setter-home",
		)
		if errLog != nil {
			t.Fatalf("LogStreamingRequest error: %v", errLog)
		}

		setter, ok := writer.(interface{ SetRequestTimestamp(time.Time) })
		if !ok {
			t.Fatalf("writer %T does not implement SetRequestTimestamp", writer)
		}
		setter.SetRequestTimestamp(inboundTS)
		setter.SetRequestTimestamp(time.Time{})

		if errStatus := writer.WriteStatus(http.StatusOK, map[string][]string{"Content-Type": {"text/event-stream"}}); errStatus != nil {
			t.Fatalf("WriteStatus error: %v", errStatus)
		}
		writer.WriteChunkAsync([]byte("data: ok\n\n"))
		if errClose := writer.Close(); errClose != nil {
			t.Fatalf("Close error: %v", errClose)
		}

		if len(stub.pushed) != 1 {
			t.Fatalf("home pushed records = %d, want 1", len(stub.pushed))
		}
		var got homeRequestLogPayload
		if errUnmarshal := json.Unmarshal(stub.pushed[0], &got); errUnmarshal != nil {
			t.Fatalf("unmarshal payload: %v", errUnmarshal)
		}

		gotTS := extractRequestInfoTimestamp(t, got.RequestLog)
		if gotTS != wantTS {
			t.Fatalf("home REQUEST INFO Timestamp = %q, want %q", gotTS, wantTS)
		}
	})

	t.Run("noop writer and nil receivers handle SetRequestTimestamp safely", func(t *testing.T) {
		var nilFileWriter *FileStreamingLogWriter
		nilFileWriter.SetRequestTimestamp(inboundTS)
		var nilHomeWriter *homeStreamingLogWriter
		nilHomeWriter.SetRequestTimestamp(inboundTS)

		logger := NewFileRequestLogger(false, t.TempDir(), "", 0)
		writer, errLog := logger.LogStreamingRequestWithTimestamp("/v1/responses", http.MethodPost, nil, nil, "stream-noop", inboundTS)
		if errLog != nil {
			t.Fatalf("LogStreamingRequestWithTimestamp error: %v", errLog)
		}
		setter, ok := writer.(interface{ SetRequestTimestamp(time.Time) })
		if !ok {
			t.Fatalf("writer %T does not implement SetRequestTimestamp", writer)
		}
		setter.SetRequestTimestamp(inboundTS)
		setter.SetRequestTimestamp(time.Time{})
		if errClose := writer.Close(); errClose != nil {
			t.Fatalf("Close error: %v", errClose)
		}
	})
}

func TestFileRequestLogger_LogStreamingRequest_ZeroTimestampFallsBackToNow(t *testing.T) {
	t.Run("local file via LogStreamingRequestWithTimestamp zero timestamp", func(t *testing.T) {
		logsDir := t.TempDir()
		logger := NewFileRequestLogger(true, logsDir, "", 0)

		before := time.Now()
		writer, errLog := logger.LogStreamingRequestWithTimestamp(
			"/v1/chat/completions",
			http.MethodPost,
			map[string][]string{"Content-Type": {"application/json"}},
			[]byte(`{"stream":true}`),
			"stream-zero-local",
			time.Time{},
		)
		after := time.Now()
		if errLog != nil {
			t.Fatalf("LogStreamingRequestWithTimestamp error: %v", errLog)
		}

		if errStatus := writer.WriteStatus(http.StatusOK, map[string][]string{"Content-Type": {"text/event-stream"}}); errStatus != nil {
			t.Fatalf("WriteStatus error: %v", errStatus)
		}
		if errClose := writer.Close(); errClose != nil {
			t.Fatalf("Close error: %v", errClose)
		}

		gotTS := extractRequestInfoTimestamp(t, readSingleLogFile(t, logsDir))
		assertTimestampNearNow(t, gotTS, before, after)
	})

	t.Run("local file via legacy LogStreamingRequest", func(t *testing.T) {
		logsDir := t.TempDir()
		logger := NewFileRequestLogger(true, logsDir, "", 0)

		before := time.Now()
		writer, errLog := logger.LogStreamingRequest(
			"/v1/chat/completions",
			http.MethodPost,
			map[string][]string{"Content-Type": {"application/json"}},
			[]byte(`{"stream":true}`),
			"stream-legacy-local",
		)
		after := time.Now()
		if errLog != nil {
			t.Fatalf("LogStreamingRequest error: %v", errLog)
		}

		if errStatus := writer.WriteStatus(http.StatusOK, map[string][]string{"Content-Type": {"text/event-stream"}}); errStatus != nil {
			t.Fatalf("WriteStatus error: %v", errStatus)
		}
		if errClose := writer.Close(); errClose != nil {
			t.Fatalf("Close error: %v", errClose)
		}

		gotTS := extractRequestInfoTimestamp(t, readSingleLogFile(t, logsDir))
		assertTimestampNearNow(t, gotTS, before, after)
	})

	t.Run("home via LogStreamingRequestWithTimestamp zero timestamp", func(t *testing.T) {
		original := currentHomeRequestLogClient
		defer func() {
			currentHomeRequestLogClient = original
		}()

		stub := &stubHomeRequestLogClient{heartbeatOK: true}
		currentHomeRequestLogClient = func() homeRequestLogClient {
			return stub
		}

		logger := NewFileRequestLogger(true, t.TempDir(), "", 0)
		logger.SetHomeEnabled(true)

		before := time.Now()
		writer, errLog := logger.LogStreamingRequestWithTimestamp(
			"/v1/responses",
			http.MethodPost,
			map[string][]string{"Content-Type": {"application/json"}},
			[]byte(`{"stream":true}`),
			"stream-zero-home",
			time.Time{},
		)
		after := time.Now()
		if errLog != nil {
			t.Fatalf("LogStreamingRequestWithTimestamp error: %v", errLog)
		}

		if errStatus := writer.WriteStatus(http.StatusOK, map[string][]string{"Content-Type": {"text/event-stream"}}); errStatus != nil {
			t.Fatalf("WriteStatus error: %v", errStatus)
		}
		if errClose := writer.Close(); errClose != nil {
			t.Fatalf("Close error: %v", errClose)
		}

		if len(stub.pushed) != 1 {
			t.Fatalf("home pushed records = %d, want 1", len(stub.pushed))
		}
		var got homeRequestLogPayload
		if errUnmarshal := json.Unmarshal(stub.pushed[0], &got); errUnmarshal != nil {
			t.Fatalf("unmarshal payload: %v", errUnmarshal)
		}

		gotTS := extractRequestInfoTimestamp(t, got.RequestLog)
		assertTimestampNearNow(t, gotTS, before, after)
	})

	t.Run("newHomeStreamingLogWriter direct zero timestamp fallback", func(t *testing.T) {
		before := time.Now()
		writer := newHomeStreamingLogWriter("/v1/responses", http.MethodPost, nil, nil, "direct-zero-home", time.Time{})
		after := time.Now()
		defer func() {
			_ = writer.Discard()
		}()

		if writer.timestamp.IsZero() {
			t.Fatal("expected non-zero timestamp on homeStreamingLogWriter")
		}
		assertTimestampNearNow(t, writer.timestamp.Format(time.RFC3339Nano), before, after)
	})
}
