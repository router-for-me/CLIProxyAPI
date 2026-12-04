package helps

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestClaudeRejectedRequestEncodingKeepsTTFTUnset(t *testing.T) {
	errorJSON := `{"type":"error","error":{"type":"invalid_request_error","message":"Unsupported Content-Encoding \"gzip\""}}`
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	if _, errWrite := writer.Write([]byte(errorJSON)); errWrite != nil || writer.Close() != nil {
		t.Fatal("gzip error body")
	}
	reporter := NewUsageReporter(context.Background(), "claude", "claude-opus-5", nil)
	client := reporter.TrackHTTPClient(&http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusBadRequest, Header: http.Header{"Content-Encoding": {"gzip"}}, Body: io.NopCloser(bytes.NewReader(compressed.Bytes())), Request: req}, nil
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
	if wire, _ := io.ReadAll(resp.Body); !bytes.Equal(wire, compressed.Bytes()) || !reporter.IsTTFTSet() {
		t.Fatal("caller must still read the original body through the usage tracker")
	}
}

func TestClaudeRejectedRequestEncodingPreservesReadError(t *testing.T) {
	errCut := errors.New("connection reset mid-body")
	resp := &http.Response{StatusCode: http.StatusBadRequest, Header: make(http.Header), Body: io.NopCloser(io.MultiReader(strings.NewReader(`{"error":"Content-Enc`), errReader{errCut}))}
	if ClaudeRejectedRequestEncoding(resp) {
		t.Fatal("a truncated body must not trigger the plaintext retry")
	}
	partial, errRead := io.ReadAll(resp.Body)
	if string(partial) != `{"error":"Content-Enc` || !errors.Is(errRead, errCut) {
		t.Fatalf("caller must see the partial body then the read error, got %q, %v", partial, errRead)
	}
}

func TestCompressClaudeRequestGates(t *testing.T) {
	for _, name := range []string{"enabled", "disabled", "custom-url", "below-min", "already-encoded"} {
		t.Run(name, func(t *testing.T) {
			cfg := &config.Config{Claude: config.ClaudeConfig{UpstreamRequestCompression: true}}
			target, body := "https://api.anthropic.com/v1/messages?beta=true", []byte(`{"messages":"`+strings.Repeat("compressible input ", 400)+`"}`)
			switch name {
			case "disabled":
				cfg.Claude.UpstreamRequestCompression = false
			case "custom-url":
				target = "https://api.kimi.com/coding/v1/messages"
			case "below-min":
				body = body[:claudeGzipMinBytes-1]
			}
			req, errNewRequest := http.NewRequestWithContext(t.Context(), http.MethodPost, target, bytes.NewReader(body))
			if errNewRequest != nil {
				t.Fatal(errNewRequest)
			}
			if name == "already-encoded" {
				req.Header.Set("Content-Encoding", "identity")
			}
			compressed := CompressClaudeRequest(req, body, cfg)
			if name != "enabled" {
				if compressed != nil {
					t.Fatalf("gate %s must keep the plaintext request", name)
				}
				return
			}
			if compressed == nil || compressed.Header.Get("Content-Encoding") != "gzip" || req.Header.Get("Content-Encoding") != "" {
				t.Fatal("eligible request must get a gzip copy without touching the original")
			}
			wire, errRead := io.ReadAll(compressed.Body)
			if errRead != nil {
				t.Fatal(errRead)
			}
			reader, errReader := gzip.NewReader(bytes.NewReader(wire))
			if errReader != nil {
				t.Fatal(errReader)
			}
			plain, errRead := io.ReadAll(reader)
			if errRead != nil || compressed.ContentLength != int64(len(wire)) || !bytes.Equal(plain, body) {
				t.Fatal("gzip copy has a wrong length or does not round-trip")
			}
		})
	}
}
