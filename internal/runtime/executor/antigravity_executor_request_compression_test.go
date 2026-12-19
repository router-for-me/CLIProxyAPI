package executor

import (
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

type antigravityObservedRequest struct {
	encoding string
	body     []byte
}

func antigravityCompressionPayload(repeats int) []byte {
	return []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"` +
		strings.Repeat("compressible payload ", repeats) + `"}]}],"generationConfig":{"maxOutputTokens":32}}}`)
}

func antigravityCompressionTestConfig() *config.Config {
	cfg := &config.Config{}
	cfg.Antigravity.UpstreamRequestCompression = true
	return cfg
}

func decodeAntigravityCapturedBody(t *testing.T, observed antigravityObservedRequest) []byte {
	t.Helper()
	if observed.encoding != "gzip" {
		return observed.body
	}
	reader, errReader := gzip.NewReader(bytes.NewReader(observed.body))
	if errReader != nil {
		t.Fatalf("new gzip reader error: %v", errReader)
	}
	defer func() {
		if errClose := reader.Close(); errClose != nil {
			t.Errorf("close gzip reader error: %v", errClose)
		}
	}()
	decoded, errRead := io.ReadAll(reader)
	if errRead != nil {
		t.Fatalf("decompress request body error: %v", errRead)
	}
	return decoded
}

func sendAntigravityCompressionTestRequest(t *testing.T, cfg *config.Config, payload []byte) antigravityObservedRequest {
	t.Helper()
	var observed antigravityObservedRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errBody := io.ReadAll(r.Body)
		if errBody != nil {
			t.Errorf("read server request body error: %v", errBody)
		}
		observed.encoding = r.Header.Get("Content-Encoding")
		observed.body = body
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer server.Close()

	req, errRequest := http.NewRequest(http.MethodPost, server.URL, bytes.NewReader(payload))
	if errRequest != nil {
		t.Fatalf("new request error: %v", errRequest)
	}
	executor := NewAntigravityExecutor(cfg)
	resp, errDo := executor.doAntigravityRequest(server.Client(), nil, "test", req, payload)
	if errDo != nil {
		t.Fatalf("doAntigravityRequest error: %v", errDo)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			t.Errorf("close response body error: %v", errClose)
		}
	}()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	return observed
}

func TestAntigravityRequest_CompressesLargePayload(t *testing.T) {
	payload := antigravityCompressionPayload(512)
	observed := sendAntigravityCompressionTestRequest(t, antigravityCompressionTestConfig(), payload)
	if observed.encoding != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", observed.encoding)
	}
	decoded := decodeAntigravityCapturedBody(t, observed)
	if !bytes.Contains(decoded, []byte("compressible payload")) {
		t.Fatalf("decompressed body lost payload content: %s", decoded)
	}
	if len(observed.body) >= len(payload) {
		t.Fatalf("compressed body size = %d, want smaller than %d", len(observed.body), len(payload))
	}
}

func TestAntigravityRequest_SkipsCompressionForSmallPayload(t *testing.T) {
	observed := sendAntigravityCompressionTestRequest(t, antigravityCompressionTestConfig(), antigravityCompressionPayload(1))
	if observed.encoding != "" {
		t.Fatalf("Content-Encoding = %q, want empty for small payload", observed.encoding)
	}
}

func TestAntigravityRequest_SkipsCompressionWhenDisabled(t *testing.T) {
	observed := sendAntigravityCompressionTestRequest(t, &config.Config{}, antigravityCompressionPayload(512))
	if observed.encoding != "" {
		t.Fatalf("Content-Encoding = %q, want empty when compression is disabled", observed.encoding)
	}
}

func TestAntigravityRequest_RespectsCompressionMinBytes(t *testing.T) {
	cfg := antigravityCompressionTestConfig()
	cfg.Antigravity.UpstreamRequestCompressionMinBytes = 1 << 20
	observed := sendAntigravityCompressionTestRequest(t, cfg, antigravityCompressionPayload(512))
	if observed.encoding != "" {
		t.Fatalf("Content-Encoding = %q, want empty below min-bytes", observed.encoding)
	}
}

func TestAntigravityRequest_SkipsCompressionBelowSavingsGate(t *testing.T) {
	payload := make([]byte, 4096)
	if _, errRead := rand.Read(payload); errRead != nil {
		t.Fatalf("generate incompressible payload error: %v", errRead)
	}
	observed := sendAntigravityCompressionTestRequest(t, antigravityCompressionTestConfig(), payload)
	if observed.encoding != "" {
		t.Fatalf("Content-Encoding = %q, want empty when gzip saves less than 1/16", observed.encoding)
	}
}

func TestDoAntigravityRequest_RetriesPlainBodyOnRejection(t *testing.T) {
	plain := antigravityCompressionPayload(512)
	cfg := antigravityCompressionTestConfig()

	for _, status := range []int{http.StatusBadRequest, http.StatusUnsupportedMediaType} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var attempts atomic.Int32
			var firstEncoding, secondEncoding string
			var secondBody []byte
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, errBody := io.ReadAll(r.Body)
				if errBody != nil {
					t.Errorf("read server request body error: %v", errBody)
				}
				if attempts.Add(1) == 1 {
					firstEncoding = r.Header.Get("Content-Encoding")
					w.WriteHeader(status)
					return
				}
				secondEncoding = r.Header.Get("Content-Encoding")
				secondBody = body
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"ok":true}`))
			}))
			defer server.Close()

			req, errRequest := http.NewRequest(http.MethodPost, server.URL, bytes.NewReader(plain))
			if errRequest != nil {
				t.Fatalf("new request error: %v", errRequest)
			}
			executor := NewAntigravityExecutor(cfg)
			resp, errDo := executor.doAntigravityRequest(server.Client(), nil, "test", req, plain)
			if errDo != nil {
				t.Fatalf("doAntigravityRequest error: %v", errDo)
			}
			defer func() {
				if errClose := resp.Body.Close(); errClose != nil {
					t.Errorf("close response body error: %v", errClose)
				}
			}()

			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200", resp.StatusCode)
			}
			if got := attempts.Load(); got != 2 {
				t.Fatalf("attempts = %d, want 2", got)
			}
			if firstEncoding != "gzip" {
				t.Fatalf("first Content-Encoding = %q, want gzip", firstEncoding)
			}
			if secondEncoding != "" {
				t.Fatalf("second Content-Encoding = %q, want empty", secondEncoding)
			}
			if !bytes.Equal(secondBody, plain) {
				t.Fatalf("retried body differs from plain payload")
			}
		})
	}
}

func TestDoAntigravityRequest_DoesNotRetryOtherStatusCodes(t *testing.T) {
	plain := antigravityCompressionPayload(512)
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	req, errRequest := http.NewRequest(http.MethodPost, server.URL, bytes.NewReader(plain))
	if errRequest != nil {
		t.Fatalf("new request error: %v", errRequest)
	}
	executor := NewAntigravityExecutor(antigravityCompressionTestConfig())
	resp, errDo := executor.doAntigravityRequest(server.Client(), nil, "test", req, plain)
	if errDo != nil {
		t.Fatalf("doAntigravityRequest error: %v", errDo)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			t.Errorf("close response body error: %v", errClose)
		}
	}()
	if got := attempts.Load(); got != 1 {
		t.Fatalf("attempts = %d, want 1", got)
	}
}
