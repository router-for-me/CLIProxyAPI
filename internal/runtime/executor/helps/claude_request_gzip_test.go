package helps

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func incompressibleTestPayload(size int) []byte {
	out := make([]byte, 0, size)
	var block [sha256.Size]byte
	for i := byte(0); len(out) < size; i++ {
		block = sha256.Sum256(append(block[:], i))
		out = append(out, block[:]...)
	}
	return out[:size]
}

func TestClaudeRejectedRequestEncodingKeepsTTFTUnset(t *testing.T) {
	errorJSON := `{"type":"error","error":{"type":"invalid_request_error","message":"Unsupported Content-Encoding \"gzip\""}}`
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	if _, errWrite := writer.Write([]byte(errorJSON)); errWrite != nil || writer.Close() != nil {
		t.Fatal("gzip error body")
	}
	reporter := NewUsageReporter(context.Background(), "claude", "claude-opus-5", nil)
	client := reporter.TrackHTTPClient(&http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusBadRequest,
			Header:     http.Header{"Content-Encoding": {"gzip"}},
			Body:       io.NopCloser(bytes.NewReader(compressed.Bytes())),
			Request:    req,
		}, nil
	})})
	req, errNewRequest := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://api.anthropic.com/v1/messages", strings.NewReader("{}"))
	if errNewRequest != nil {
		t.Fatal(errNewRequest)
	}
	resp, errDo := client.Do(req)
	if errDo != nil {
		t.Fatal(errDo)
	}
	if !ClaudeRejectedRequestEncoding(resp) {
		t.Fatal("gzip-encoded encoding rejection was not detected")
	}
	if reporter.IsTTFTSet() {
		t.Fatal("probing the discarded rejection committed TTFT")
	}
	wire, errRead := io.ReadAll(resp.Body)
	if errRead != nil {
		t.Fatalf("read replayed body: %v", errRead)
	}
	if !bytes.Equal(wire, compressed.Bytes()) || !reporter.IsTTFTSet() {
		t.Fatal("caller must still read the original body through the usage tracker")
	}
}

func TestClaudeRejectedRequestEncodingPreservesReadError(t *testing.T) {
	errCut := errors.New("connection reset mid-body")
	resp := &http.Response{
		StatusCode: http.StatusBadRequest,
		Header:     make(http.Header),
		Body:       io.NopCloser(io.MultiReader(strings.NewReader(`{"error":"Content-Enc`), errReader{errCut})),
	}
	if ClaudeRejectedRequestEncoding(resp) {
		t.Fatal("a truncated body must not trigger the plaintext retry")
	}
	partial, errRead := io.ReadAll(resp.Body)
	if string(partial) != `{"error":"Content-Enc` || !errors.Is(errRead, errCut) {
		t.Fatalf("caller must see the partial body then the read error, got %q, %v", partial, errRead)
	}
}

func TestClaudeRejectedRequestEncodingStatusesAndMessages(t *testing.T) {
	if ClaudeRejectedRequestEncoding(nil) {
		t.Fatal("nil response must not trigger retry")
	}
	for _, tt := range []struct {
		name   string
		status int
		body   string
		want   bool
	}{
		{name: "415", status: http.StatusUnsupportedMediaType, body: "unsupported media type", want: true},
		{name: "400-request-body-encoding", status: http.StatusBadRequest, body: `{"type":"error","error":{"type":"request_body_encoding_unsupported"}}`, want: true},
		{name: "400-content-encoding", status: http.StatusBadRequest, body: `{"type":"error","error":{"message":"Invalid Content-Encoding header"}}`, want: true},
		{name: "400-structured-code", status: http.StatusBadRequest, body: `{"type":"error","error":{"type":"invalid_request_error","code":"request_body_encoding_unsupported","message":"unsupported"}}`, want: true},
		{name: "400-plaintext-proxy-encoding", status: http.StatusBadRequest, body: "Unsupported Content-Encoding: gzip", want: true},
		{name: "400-prompt-too-long", status: http.StatusBadRequest, body: `{"type":"error","error":{"message":"prompt is too long"}}`, want: false},
		{name: "400-tool-schema-property-invalid", status: http.StatusBadRequest, body: `{"type":"error","error":{"type":"invalid_request_error","message":"tools.0.input_schema.properties.content-encoding: invalid schema"}}`, want: false},
		{name: "400-tool-schema-property-unsupported", status: http.StatusBadRequest, body: `{"type":"error","error":{"type":"invalid_request_error","message":"tools.0.input_schema.properties.content-encoding: unsupported schema keyword"}}`, want: false},
		{name: "400-tool-param-missing", status: http.StatusBadRequest, body: `{"type":"error","error":{"type":"invalid_request_error","message":"Missing required parameter 'content-encoding'"}}`, want: false},
		{name: "400-tool-param-invalid-type", status: http.StatusBadRequest, body: `{"type":"error","error":{"type":"invalid_request_error","message":"Tool parameter \"content-encoding\" has invalid type"}}`, want: false},
		{name: "400-unrelated-json-field", status: http.StatusBadRequest, body: `{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long"},"debug":{"header":"Unsupported Content-Encoding \"gzip\""}}`, want: false},
		{name: "400-dotted-suffix-property", status: http.StatusBadRequest, body: `{"type":"error","error":{"type":"invalid_request_error","message":"Property content-encoding.type is not supported"}}`, want: false},
		{name: "400-quoted-header-rejected", status: http.StatusBadRequest, body: `{"type":"error","error":{"type":"invalid_request_error","message":"Header \"Content-Encoding\" is not supported"}}`, want: true},
		{name: "400-tool-param-quoted-not-supported", status: http.StatusBadRequest, body: `{"type":"error","error":{"type":"invalid_request_error","message":"Tool parameter 'content-encoding' is not supported"}}`, want: false},
		{name: "400-tool-param-unquoted-not-supported", status: http.StatusBadRequest, body: `{"type":"error","error":{"type":"invalid_request_error","message":"Tool parameter content-encoding is not supported"}}`, want: false},
		{name: "400-tool-schema-request-body-encoding", status: http.StatusBadRequest, body: `{"type":"error","error":{"type":"invalid_request_error","message":"tools.0.input_schema.properties.request_body_encoding: invalid schema"}}`, want: false},
		{name: "400-tool-schema-request-body-encoding-unsupported", status: http.StatusBadRequest, body: `{"type":"error","error":{"type":"invalid_request_error","message":"tools.0.input_schema.properties.request_body_encoding_unsupported: invalid schema"}}`, want: false},
		{name: "400-field-request-body-encoding", status: http.StatusBadRequest, body: `{"type":"error","error":{"type":"invalid_request_error","message":"Field request_body_encoding is not supported in this tool"}}`, want: false},
		{name: "500-with-encoding-text", status: http.StatusInternalServerError, body: `{"error":"Unsupported Content-Encoding"}`, want: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resp := &http.Response{
				StatusCode: tt.status,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(tt.body)),
			}
			if got := ClaudeRejectedRequestEncoding(resp); got != tt.want {
				t.Fatalf("ClaudeRejectedRequestEncoding() = %t, want %t", got, tt.want)
			}
			after, errRead := io.ReadAll(resp.Body)
			if errRead != nil || string(after) != tt.body {
				t.Fatalf("body after probe = %q (err=%v), want %q", after, errRead, tt.body)
			}
		})
	}
}

type scriptedChunkReader struct {
	chunks [][]byte
	times  []time.Time
	index  int
	clock  *time.Time
}

func (r *scriptedChunkReader) Read(p []byte) (int, error) {
	if r.index >= len(r.chunks) {
		return 0, io.EOF
	}
	if r.index < len(r.times) && r.clock != nil {
		*r.clock = r.times[r.index]
	}
	n := copy(p, r.chunks[r.index])
	if n < len(r.chunks[r.index]) {
		r.chunks[r.index] = r.chunks[r.index][n:]
	} else {
		r.index++
	}
	return n, nil
}

func TestClaudeRejectedRequestEncodingNonRetryPreservesFirstByteTTFT(t *testing.T) {
	t0 := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	now := t0
	reporter := NewUsageReporter(context.Background(), "claude", "claude-opus-5", nil)
	reporter.ttftMu.Lock()
	reporter.ttftStart = t0
	reporter.ttftMu.Unlock()

	chunks := [][]byte{
		[]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"prompt `),
		[]byte(`is too long"}}`),
	}
	chunkTimes := []time.Time{
		t0.Add(15 * time.Millisecond),
		t0.Add(500 * time.Millisecond),
	}
	resp := &http.Response{
		StatusCode: http.StatusBadRequest,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(&scriptedChunkReader{
			chunks: chunks,
			times:  chunkTimes,
			clock:  &now,
		}),
	}
	reporter.ObserveResponse(resp)

	if claudeRejectedRequestEncoding(resp, func() time.Time { return now }) {
		t.Fatal("ordinary 400 must not trigger encoding retry")
	}
	if !reporter.IsTTFTSet() {
		t.Fatal("non-retried 400 must commit first-byte TTFT")
	}
	if got := reporter.ttftDuration(); got != 15*time.Millisecond {
		t.Fatalf("TTFT = %v, want 15ms (first-byte arrival, not 500ms end-of-body)", got)
	}
	// Reading the replayed body later must not alter the already committed TTFT.
	now = t0.Add(900 * time.Millisecond)
	replayed, errRead := io.ReadAll(resp.Body)
	if errRead != nil {
		t.Fatalf("read replayed body: %v", errRead)
	}
	wantBody := `{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long"}}`
	if string(replayed) != wantBody {
		t.Fatalf("replayed body = %q, want %q", replayed, wantBody)
	}
	if got := reporter.ttftDuration(); got != 15*time.Millisecond {
		t.Fatalf("TTFT after replay = %v, want 15ms", got)
	}
}

func TestCompressClaudeRequestGates(t *testing.T) {
	if CompressClaudeRequest(nil, bytes.Repeat([]byte("a"), claudeGzipMinBytes), &config.Config{Claude: config.ClaudeConfig{UpstreamRequestCompression: true}}) != nil {
		t.Fatal("nil request must return nil")
	}
	for _, name := range []string{
		"enabled",
		"at-min",
		"disabled",
		"nil-config",
		"custom-url",
		"custom-port",
		"below-min",
		"already-encoded",
		"already-encoded-non-canonical",
		"no-size-benefit",
	} {
		t.Run(name, func(t *testing.T) {
			cfg := &config.Config{Claude: config.ClaudeConfig{UpstreamRequestCompression: true}}
			target := "https://api.anthropic.com/v1/messages?beta=true"
			body := []byte(`{"messages":"` + strings.Repeat("compressible input ", 400) + `"}`)
			switch name {
			case "at-min":
				body = bytes.Repeat([]byte("a"), claudeGzipMinBytes)
			case "disabled":
				cfg.Claude.UpstreamRequestCompression = false
			case "nil-config":
				cfg = nil
			case "custom-url":
				target = "https://api.kimi.com/coding/v1/messages"
			case "custom-port":
				target = "https://api.anthropic.com:8443/v1/messages"
			case "below-min":
				body = body[:claudeGzipMinBytes-1]
			case "no-size-benefit":
				body = incompressibleTestPayload(claudeGzipMinBytes)
			}
			req, errNewRequest := http.NewRequestWithContext(t.Context(), http.MethodPost, target, bytes.NewReader(body))
			if errNewRequest != nil {
				t.Fatal(errNewRequest)
			}
			// Simulate wire-cased non-canonical headers applied prior to compression.
			req.Header["anthropic-beta"] = []string{"claude-code-20250219"}
			req.Header["X-Stainless-OS"] = []string{"MacOS"}
			switch name {
			case "already-encoded":
				req.Header.Set("Content-Encoding", "identity")
			case "already-encoded-non-canonical":
				req.Header["content-encoding"] = []string{"br"}
			}
			compressed := CompressClaudeRequest(req, body, cfg)
			wantCompressed := name == "enabled" || name == "at-min"
			if !wantCompressed {
				if compressed != nil {
					t.Fatalf("gate %s must keep the plaintext request", name)
				}
				return
			}
			if compressed == nil || compressed.Header.Get("Content-Encoding") != "gzip" || req.Header.Get("Content-Encoding") != "" {
				t.Fatal("eligible request must get a gzip copy without touching the original")
			}
			if vals := compressed.Header["anthropic-beta"]; len(vals) != 1 || vals[0] != "claude-code-20250219" {
				t.Fatalf("wire-cased anthropic-beta header was not preserved: %#v", compressed.Header)
			}
			if vals := compressed.Header["X-Stainless-OS"]; len(vals) != 1 || vals[0] != "MacOS" {
				t.Fatalf("wire-cased X-Stainless-OS header was not preserved: %#v", compressed.Header)
			}
			wire, errRead := io.ReadAll(compressed.Body)
			if errRead != nil {
				t.Fatal(errRead)
			}
			if compressed.ContentLength != int64(len(wire)) || len(wire) >= len(body) {
				t.Fatalf("invalid compressed size: ContentLength=%d wire=%d plain=%d", compressed.ContentLength, len(wire), len(body))
			}
			reader, errReader := gzip.NewReader(bytes.NewReader(wire))
			if errReader != nil {
				t.Fatal(errReader)
			}
			defer func() {
				if errClose := reader.Close(); errClose != nil {
					t.Errorf("close gzip reader: %v", errClose)
				}
			}()
			plain, errPlain := io.ReadAll(reader)
			if errPlain != nil || !bytes.Equal(plain, body) {
				t.Fatalf("gzip copy does not round-trip: err=%v", errPlain)
			}
			replayBody, errGetBody := compressed.GetBody()
			if errGetBody != nil {
				t.Fatalf("GetBody() error = %v", errGetBody)
			}
			defer func() {
				if errClose := replayBody.Close(); errClose != nil {
					t.Errorf("close replay body: %v", errClose)
				}
			}()
			replayWire, errReplayRead := io.ReadAll(replayBody)
			if errReplayRead != nil || !bytes.Equal(replayWire, wire) {
				t.Fatalf("GetBody() replay mismatch: err=%v", errReplayRead)
			}
		})
	}
}
