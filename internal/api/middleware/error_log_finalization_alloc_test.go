package middleware

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/klauspost/compress/zstd"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

func TestErrorLogFinalizationAvoidsLargeIntermediateAllocations(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const payloadSize = int(maxDeferredErrorRequestBodyBytes) + (2 << 20) // 34 MiB (> 32 MiB capture cap)
	const maxExtraErrorLogAlloc = 4 << 20                                 // 4 MiB margin vs ~64-96 MiB before streaming

	payload := bytes.Repeat([]byte("a"), payloadSize)
	cfg := &config.Config{}

	runScenario := func(t *testing.T, statuses []int) (uint64, string, []os.DirEntry) {
		t.Helper()

		logsDir := t.TempDir()
		logger := logging.NewFileRequestLogger(false, logsDir, "", 10)

		router := gin.New()
		router.Use(RequestLoggingMiddleware(logger))
		router.POST("/v1/responses", func(c *gin.Context) {
			if _, errCopy := io.Copy(io.Discard, c.Request.Body); errCopy != nil {
				c.Status(http.StatusInternalServerError)
				return
			}
			executorCtx := context.WithValue(c.Request.Context(), "gin", c)
			for _, status := range statuses {
				helps.RecordAPIRequest(executorCtx, cfg, helps.UpstreamRequestLog{
					URL:    "https://api.example.com/v1/responses",
					Method: http.MethodPost,
					Headers: http.Header{
						"Content-Type":  []string{"application/json"},
						"Authorization": []string{"Bearer upstream-secret-token-12345"},
						"Cookie":        []string{"session=upstream-cookie-secret"},
					},
					Body: payload,
				})
				respHeaders := http.Header{
					"Content-Type": []string{"application/json"},
					"Set-Cookie":   []string{"sid=upstream-set-cookie-secret"},
				}
				if status == http.StatusOK {
					respHeaders.Set("Content-Type", "text/event-stream")
				}
				helps.RecordAPIResponseMetadata(executorCtx, cfg, status, respHeaders)
				if status == http.StatusOK {
					helps.AppendAPIResponseChunk(executorCtx, cfg, []byte("data: {\"type\":\"response.completed\"}\n\n"))
				} else {
					helps.AppendAPIResponseChunk(executorCtx, cfg, []byte(`{"error":"upstream rejected"}`))
				}
			}

			finalStatus := statuses[len(statuses)-1]
			if finalStatus == http.StatusOK {
				c.Header("Content-Type", "text/event-stream")
				c.Status(http.StatusOK)
				_, _ = c.Writer.Write([]byte("data: {\"type\":\"response.completed\"}\n\n"))
				return
			}
			c.Header("Content-Type", "application/json")
			c.Status(finalStatus)
			_, _ = c.Writer.Write([]byte(`{"error":"upstream rejected"}`))
		})

		req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer client-secret-token-67890")
		req.Header.Set("Session-Id", "sess-alloc-test")
		rec := httptest.NewRecorder()

		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		router.ServeHTTP(rec, req)
		runtime.ReadMemStats(&after)

		if rec.Code != statuses[len(statuses)-1] {
			t.Fatalf("status = %d, want %d", rec.Code, statuses[len(statuses)-1])
		}

		entries, errReadDir := os.ReadDir(logsDir)
		if errReadDir != nil {
			t.Fatalf("read logsDir: %v", errReadDir)
		}
		var logPath string
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), "error-") && strings.HasSuffix(entry.Name(), ".log") {
				logPath = filepath.Join(logsDir, entry.Name())
			}
		}
		return after.TotalAlloc - before.TotalAlloc, logPath, entries
	}

	baselineAlloc, baselineLog, baselineEntries := runScenario(t, []int{http.StatusOK})
	if baselineLog != "" || len(baselineEntries) != 0 {
		t.Fatalf("expected no logs or temp files on 200, got log=%q entries=%d", baselineLog, len(baselineEntries))
	}

	singleFailAlloc, singleLogPath, singleEntries := runScenario(t, []int{http.StatusBadRequest})
	if singleLogPath == "" {
		t.Fatal("expected error log for single 400 failure")
	}
	if len(singleEntries) != 1 {
		t.Fatalf("expected only 1 file (error log) after temp cleanup, got %d entries", len(singleEntries))
	}
	if singleFailAlloc > baselineAlloc+maxExtraErrorLogAlloc {
		t.Errorf("single 400 error log finalization allocated %d bytes over baseline %d (extra=%d, want <= %d)",
			singleFailAlloc, baselineAlloc, singleFailAlloc-baselineAlloc, maxExtraErrorLogAlloc)
	}

	multiFailAlloc, multiLogPath, multiEntries := runScenario(t, []int{http.StatusTooManyRequests, http.StatusTooManyRequests, http.StatusBadRequest})
	if multiLogPath == "" {
		t.Fatal("expected error log for 429->429->400 failure")
	}
	if len(multiEntries) != 1 {
		t.Fatalf("expected only 1 file (error log) after temp cleanup, got %d entries", len(multiEntries))
	}
	if multiFailAlloc > baselineAlloc+maxExtraErrorLogAlloc {
		t.Errorf("multi-attempt 429->429->400 error log finalization allocated %d bytes over baseline %d (extra=%d, want <= %d)",
			multiFailAlloc, baselineAlloc, multiFailAlloc-baselineAlloc, maxExtraErrorLogAlloc)
	}

	// Verify diagnostic completeness, redaction, truncation markers, and retry history on multi-attempt log.
	multiContent, errRead := os.ReadFile(multiLogPath)
	if errRead != nil {
		t.Fatalf("read multi error log: %v", errRead)
	}
	for _, want := range []string{
		"=== REQUEST INFO ===",
		"Upstream Transport: http",
		"=== REQUEST BODY ===",
		"[REQUEST BODY TRUNCATED: captured first 33554432 bytes]",
		"=== API REQUEST 1 ===",
		"[API REQUEST BODY TRUNCATED: captured first 33554432 bytes]",
		"=== API REQUEST 2 ===",
		"[API REQUEST BODY TRUNCATED: captured first 0 bytes]",
		"=== API REQUEST 3 ===",
		"=== API RESPONSE 1 ===",
		"=== API RESPONSE 2 ===",
		"=== API RESPONSE 3 ===",
		"=== RESPONSE ===",
	} {
		if !bytes.Contains(multiContent, []byte(want)) {
			t.Errorf("multi-attempt error log missing expected marker %q", want)
		}
	}
	for _, secret := range []string{
		"client-secret-token-67890",
		"upstream-secret-token-12345",
		"upstream-cookie-secret",
		"upstream-set-cookie-secret",
	} {
		if bytes.Contains(multiContent, []byte(secret)) {
			t.Errorf("multi-attempt error log leaked unmasked secret %q", secret)
		}
	}

	t.Logf("allocs: baseline=%d single400=%d (+%d) multi429x2_400=%d (+%d)",
		baselineAlloc, singleFailAlloc, int64(singleFailAlloc)-int64(baselineAlloc),
		multiFailAlloc, int64(multiFailAlloc)-int64(baselineAlloc))
}

func TestErrorLogStreamingMatchesBufferedFormatAndEdgeCases(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("streaming request body and deferred api requests match buffered output", func(t *testing.T) {
		reqPayload := bytes.Repeat([]byte("Q"), int(maxErrorOnlyCapturedRequestBodyBytes)+(128<<10))
		upstreamPayload := bytes.Repeat([]byte("U"), 64<<10)
		ts := time.Date(2026, 12, 21, 5, 37, 14, 0, time.UTC)
		headers := map[string][]string{
			"Content-Type":  {"application/json"},
			"Authorization": {"Bearer super-secret-client-token"},
			"X-Custom":      {"first", "second"},
		}
		respHeaders := map[string][]string{
			"X-Request-Id": {"req-parity-12345678"},
			"Content-Type": {"application/json"},
			"Set-Cookie":   {"a=1", "b=2"},
		}
		respBody := []byte(`{"error":"bad request"}`)

		srcDir := t.TempDir()
		src, errSrc := logging.NewFileBodySourceInDir(srcDir, "req")
		if errSrc != nil {
			t.Fatalf("NewFileBodySourceInDir: %v", errSrc)
		}
		defer func() {
			if errClean := src.Cleanup(); errClean != nil {
				t.Errorf("Cleanup: %v", errClean)
			}
		}()
		if errAppend := src.AppendBytes(reqPayload); errAppend != nil {
			t.Fatalf("AppendBytes: %v", errAppend)
		}

		marker := "[REQUEST BODY TRUNCATED: captured first 1179648 bytes]"
		capture := logging.NewDeferredAPICapture()
		defer capture.Close()
		cfg := &config.Config{}
		ctx := logging.WithDeferredAPICapture(context.Background(), capture)
		helps.RecordAPIRequest(ctx, cfg, helps.UpstreamRequestLog{
			URL:     "https://api.example.com/v1/responses",
			Method:  http.MethodPost,
			Headers: http.Header{"Authorization": []string{"Bearer upstream-secret"}},
			Body:    upstreamPayload,
		})
		helps.RecordAPIRequest(ctx, cfg, helps.UpstreamRequestLog{
			URL:     "https://api.example.com/v1/responses",
			Method:  http.MethodPost,
			Headers: http.Header{"Cookie": []string{"sid=secret-cookie"}},
			Body:    []byte(`{"retry":2}`),
		})

		streamDir := t.TempDir()
		streamLogger := logging.NewFileRequestLogger(false, streamDir, "", 10)
		errStream := streamLogger.LogRequestInput(logging.NonStreamingLogInput{
			URL:               "/v1/responses",
			Method:            http.MethodPost,
			RequestHeaders:    headers,
			RequestBodyWriter: &deferredRequestBodyWriter{source: src, statusMarker: marker},
			StatusCode:        http.StatusBadRequest,
			ResponseHeaders:   respHeaders,
			Response:          respBody,
			APIRequestWriter:  capture.APIRequestsWriter(),
			Force:             true,
			RequestID:         "req-parity-12345678",
			RequestTimestamp:  ts,
		})
		if errStream != nil {
			t.Fatalf("LogRequestInput: %v", errStream)
		}

		bufferedDir := t.TempDir()
		bufferedLogger := logging.NewFileRequestLogger(false, bufferedDir, "", 10)
		bufferedBody := append(append(bytes.Clone(reqPayload), '\n'), marker...)
		errBuffered := bufferedLogger.LogRequestWithOptions(
			"/v1/responses",
			http.MethodPost,
			headers,
			bufferedBody,
			http.StatusBadRequest,
			respHeaders,
			respBody,
			nil,
			capture.RenderAPIRequests(),
			nil,
			nil,
			nil,
			true,
			"req-parity-12345678",
			ts,
			time.Time{},
		)
		if errBuffered != nil {
			t.Fatalf("LogRequestWithOptions: %v", errBuffered)
		}

		readSingleLog := func(dir string) []byte {
			entries, errDir := os.ReadDir(dir)
			if errDir != nil || len(entries) != 1 {
				t.Fatalf("dir %s entries=%d err=%v, want 1", dir, len(entries), errDir)
			}
			data, errFile := os.ReadFile(filepath.Join(dir, entries[0].Name()))
			if errFile != nil {
				t.Fatalf("read log: %v", errFile)
			}
			return data
		}

		streamBytes := readSingleLog(streamDir)
		bufferedBytes := readSingleLog(bufferedDir)
		if !bytes.Equal(streamBytes, bufferedBytes) {
			t.Fatalf("streaming error log differs from buffered log (stream len=%d, buffered len=%d)", len(streamBytes), len(bufferedBytes))
		}
		if bytes.Contains(streamBytes, []byte("super-secret-client-token")) {
			t.Fatal("streaming error log leaked unmasked client Authorization token")
		}
		wantReqHeaders := "=== HEADERS ===\nAuthorization: " +
			util.MaskSensitiveHeaderValue("Authorization", "Bearer super-secret-client-token") +
			"\nContent-Type: application/json\nX-Custom: first\nX-Custom: second\n"
		if !bytes.Contains(streamBytes, []byte(wantReqHeaders)) {
			t.Fatalf("streaming error log missing expected deterministic request headers block %q", wantReqHeaders)
		}
		wantRespHeaders := "\nHeaders:\nContent-Type: application/json\nSet-Cookie: a=1\nSet-Cookie: b=2\nX-Request-Id: req-parity-12345678\n"
		if !bytes.Contains(streamBytes, []byte(wantRespHeaders)) {
			t.Fatalf("streaming error log missing expected deterministic response headers block %q", wantRespHeaders)
		}
	})

	t.Run("compressed spilled request body still decodes for error log", func(t *testing.T) {
		for _, enc := range []string{"gzip", "zstd"} {
			t.Run(enc, func(t *testing.T) {
				raw := append([]byte(`{"marker":"compressed-spilled","pad":"`), bytes.Repeat([]byte("z"), int(maxErrorOnlyCapturedRequestBodyBytes)+(128<<10))...)
				raw = append(raw, []byte(`"}`)...)
				var compressed bytes.Buffer
				if enc == "gzip" {
					gz, errNew := gzip.NewWriterLevel(&compressed, gzip.NoCompression)
					if errNew != nil {
						t.Fatalf("gzip.NewWriterLevel: %v", errNew)
					}
					if _, errW := gz.Write(raw); errW != nil {
						t.Fatalf("gzip write: %v", errW)
					}
					if errC := gz.Close(); errC != nil {
						t.Fatalf("gzip close: %v", errC)
					}
				} else {
					// Use random-like incompressible chunks so compressed size exceeds 1 MiB and spills to FileBodySource.
					var pattern bytes.Buffer
					pattern.WriteString(`{"marker":"compressed-spilled","pad":"`)
					var state uint64 = 0x9e3779b97f4a7c15
					const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
					for pattern.Len() < int(maxErrorOnlyCapturedRequestBodyBytes)+(256<<10) {
						state ^= state << 13
						state ^= state >> 7
						state ^= state << 17
						pattern.WriteByte(alphabet[state%uint64(len(alphabet))])
					}
					pattern.WriteString(`"}`)
					raw = pattern.Bytes()
					zw, errNew := zstd.NewWriter(&compressed, zstd.WithEncoderLevel(zstd.SpeedFastest))
					if errNew != nil {
						t.Fatalf("zstd.NewWriter: %v", errNew)
					}
					if _, errW := zw.Write(raw); errW != nil {
						t.Fatalf("zstd write: %v", errW)
					}
					if errC := zw.Close(); errC != nil {
						t.Fatalf("zstd close: %v", errC)
					}
				}
				if int64(compressed.Len()) <= maxErrorOnlyCapturedRequestBodyBytes {
					t.Fatalf("compressed payload (%d bytes) did not exceed spill threshold", compressed.Len())
				}

				logsDir := t.TempDir()
				logger := logging.NewFileRequestLogger(false, logsDir, "", 10)
				router := gin.New()
				router.Use(RequestLoggingMiddleware(logger))
				router.POST("/v1/responses", func(c *gin.Context) {
					_, _ = io.Copy(io.Discard, c.Request.Body)
					c.JSON(http.StatusBadRequest, gin.H{"error": "rejected"})
				})

				req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(compressed.Bytes()))
				req.Header.Set("Content-Encoding", enc)
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)

				entries, errDir := os.ReadDir(logsDir)
				if errDir != nil || len(entries) != 1 {
					t.Fatalf("expected 1 error log file, got entries=%d err=%v", len(entries), errDir)
				}
				content, errRead := os.ReadFile(filepath.Join(logsDir, entries[0].Name()))
				if errRead != nil {
					t.Fatalf("read error log: %v", errRead)
				}
				if !bytes.Contains(content, []byte(`"marker":"compressed-spilled"`)) {
					t.Fatalf("error log for %s compressed body did not contain decoded marker", enc)
				}
			})
		}
	})

	t.Run("upstream request without response suppresses synthesized API_RESPONSE fallback", func(t *testing.T) {
		logsDir := t.TempDir()
		logger := logging.NewFileRequestLogger(false, logsDir, "", 10)
		cfg := &config.Config{}
		router := gin.New()
		router.Use(RequestLoggingMiddleware(logger))
		router.POST("/v1/responses", func(c *gin.Context) {
			_, _ = io.Copy(io.Discard, c.Request.Body)
			executorCtx := context.WithValue(c.Request.Context(), "gin", c)
			helps.RecordAPIRequest(executorCtx, cfg, helps.UpstreamRequestLog{
				URL:    "https://api.example.com/v1/responses",
				Method: http.MethodPost,
				Body:   []byte(`{"input":"hello"}`),
			})
			c.Set("API_RESPONSE", []byte(`{"error":"synthesized proxy fallback"}`))
			c.JSON(http.StatusBadGateway, gin.H{"error": "dial failed"})
		})

		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"input":"hello"}`))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		entries, errDir := os.ReadDir(logsDir)
		if errDir != nil || len(entries) != 1 {
			t.Fatalf("expected 1 error log file, got entries=%d err=%v", len(entries), errDir)
		}
		content, errRead := os.ReadFile(filepath.Join(logsDir, entries[0].Name()))
		if errRead != nil {
			t.Fatalf("read error log: %v", errRead)
		}
		if !bytes.Contains(content, []byte("Upstream Transport: http")) {
			t.Fatal("missing Upstream Transport: http when only streaming API request exists")
		}
		if !bytes.Contains(content, []byte("=== API REQUEST 1 ===")) {
			t.Fatal("missing API REQUEST 1 section")
		}
		if bytes.Contains(content, []byte("synthesized proxy fallback")) {
			t.Fatal("streaming deferred API request failed to suppress synthesized API_RESPONSE fallback")
		}
	})

	t.Run("unreadable request body capture source still preserves downstream diagnostics", func(t *testing.T) {
		logsDir := t.TempDir()
		logger := logging.NewFileRequestLogger(false, logsDir, "", 10)
		cfg := &config.Config{}
		payload := bytes.Repeat([]byte("R"), int(maxErrorOnlyCapturedRequestBodyBytes)+(64<<10))

		router := gin.New()
		router.Use(RequestLoggingMiddleware(logger))
		router.POST("/v1/responses", func(c *gin.Context) {
			if _, errCopy := io.Copy(io.Discard, c.Request.Body); errCopy != nil {
				c.Status(http.StatusInternalServerError)
				return
			}
			// Force a source-side read failure while keeping the log directory writable by replacing
			// the captured part file with a directory (fails open/read on both Unix and Windows, including root).
			capture, okCapture := c.Request.Body.(*deferredRequestBodyCapture)
			if !okCapture || capture == nil || capture.source == nil {
				t.Fatal("expected spilled deferredRequestBodyCapture source")
			}
			if errFinish := capture.Finish(); errFinish != nil {
				t.Fatalf("Finish: %v", errFinish)
			}
			paths := capture.source.Paths()
			if len(paths) != 1 {
				t.Fatalf("expected 1 capture part path, got %d", len(paths))
			}
			if errRemove := os.Remove(paths[0]); errRemove != nil {
				t.Fatalf("remove capture part: %v", errRemove)
			}
			if errMkdir := os.Mkdir(paths[0], 0o755); errMkdir != nil {
				t.Fatalf("replace capture part with dir: %v", errMkdir)
			}

			executorCtx := context.WithValue(c.Request.Context(), "gin", c)
			helps.RecordAPIRequest(executorCtx, cfg, helps.UpstreamRequestLog{
				URL:    "https://api.example.com/v1/responses",
				Method: http.MethodPost,
				Body:   []byte(`{"input":"upstream-preserved"}`),
			})
			helps.RecordAPIResponseMetadata(executorCtx, cfg, http.StatusBadRequest, http.Header{"Content-Type": []string{"application/json"}})
			helps.AppendAPIResponseChunk(executorCtx, cfg, []byte(`{"error":"upstream-error-preserved"}`))

			c.JSON(http.StatusBadRequest, gin.H{"error": "downstream-error-preserved"})
		})

		req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(payload))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		entries, errDir := os.ReadDir(logsDir)
		if errDir != nil || len(entries) != 1 {
			t.Fatalf("expected 1 error log file after cleanup, got entries=%d err=%v", len(entries), errDir)
		}
		content, errRead := os.ReadFile(filepath.Join(logsDir, entries[0].Name()))
		if errRead != nil {
			t.Fatalf("read error log: %v", errRead)
		}
		for _, want := range []string{
			"=== REQUEST INFO ===",
			"=== REQUEST BODY ===",
			"=== API REQUEST 1 ===",
			"upstream-preserved",
			"=== API RESPONSE 1 ===",
			"upstream-error-preserved",
			"=== RESPONSE ===",
			"downstream-error-preserved",
		} {
			if !bytes.Contains(content, []byte(want)) {
				t.Errorf("error log missing %q when capture source failed to read", want)
			}
		}
	})

	t.Run("destination write error still propagates from deferredRequestBodyWriter", func(t *testing.T) {
		src, errSrc := logging.NewFileBodySourceInDir(t.TempDir(), "dst-err")
		if errSrc != nil {
			t.Fatalf("NewFileBodySourceInDir: %v", errSrc)
		}
		defer func() {
			if errClean := src.Cleanup(); errClean != nil {
				t.Errorf("Cleanup: %v", errClean)
			}
		}()
		if errAppend := src.AppendBytes([]byte("payload-bytes")); errAppend != nil {
			t.Fatalf("AppendBytes: %v", errAppend)
		}
		errDiskFull := errors.New("simulated destination write failure")
		writer := &deferredRequestBodyWriter{source: src}
		_, errWrite := writer.WriteTo(errWriter{err: errDiskFull})
		if !errors.Is(errWrite, errDiskFull) {
			t.Fatalf("WriteTo error = %v, want %v", errWrite, errDiskFull)
		}
	})
}

type errWriter struct {
	err error
}

func (e errWriter) Write(_ []byte) (int, error) {
	return 0, e.err
}
