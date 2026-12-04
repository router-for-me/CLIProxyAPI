package executor

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func claudeCompressionConfig() *config.Config {
	return &config.Config{Claude: config.ClaudeConfig{UpstreamRequestCompression: true}}
}

func claudeCompressionPayload() []byte {
	return []byte(`{"model":"claude-opus-5","max_tokens":16,"messages":[{"role":"user","content":"` + strings.Repeat("compressible input ", 400) + `"}]}`)
}

func gunzipClaudeTestBody(t *testing.T, wire []byte) []byte {
	t.Helper()
	reader, errReader := gzip.NewReader(bytes.NewReader(wire))
	if errReader != nil {
		t.Fatalf("gzip reader: %v", errReader)
	}
	plain, errRead := io.ReadAll(reader)
	if errRead != nil {
		t.Fatalf("gunzip: %v", errRead)
	}
	return plain
}

type claudeRecordedRequest struct {
	encoding string
	body     []byte
}

func TestClaudeUpstreamCompression_RejectionRetry(t *testing.T) {
	for _, tt := range []struct {
		name      string
		status    int
		message   string
		wantCalls int
	}{
		{name: "415", status: http.StatusUnsupportedMediaType, message: "Content-Encoding br or dcb is not accepted.", wantCalls: 2},
		{name: "400-encoding", status: http.StatusBadRequest, message: `Unsupported Content-Encoding \"gzip\"`, wantCalls: 2},
		{name: "400-other", status: http.StatusBadRequest, message: "prompt is too long", wantCalls: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			body := claudeCompressionPayload()
			errorJSON := `{"type":"error","error":{"type":"invalid_request_error","message":"` + tt.message + `"}}`
			var recorded []claudeRecordedRequest
			client := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				wire, errRead := io.ReadAll(req.Body)
				if errRead != nil {
					t.Fatal(errRead)
				}
				recorded = append(recorded, claudeRecordedRequest{encoding: req.Header.Get("Content-Encoding"), body: wire})
				if len(recorded) == 1 {
					return &http.Response{StatusCode: tt.status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(errorJSON))}, nil
				}
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("{}"))}, nil
			})}
			req, errNewRequest := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://api.anthropic.com/v1/messages?beta=true", bytes.NewReader(body))
			if errNewRequest != nil {
				t.Fatal(errNewRequest)
			}
			resp, errDo := doClaudeUpstreamRequest(client, req, body, claudeCompressionConfig())
			if errDo != nil {
				t.Fatal(errDo)
			}
			respBody, errRead := io.ReadAll(resp.Body)
			if errRead != nil {
				t.Fatal(errRead)
			}
			if len(recorded) != tt.wantCalls || recorded[0].encoding != "gzip" {
				t.Fatalf("calls=%d first encoding=%q, want %d starting with gzip", len(recorded), recorded[0].encoding, tt.wantCalls)
			}
			if tt.wantCalls == 1 && string(respBody) != errorJSON {
				t.Fatalf("non-retried rejection must reach the caller intact: %s", respBody)
			}
			if tt.wantCalls == 2 && (recorded[1].encoding != "" || !bytes.Equal(recorded[1].body, body)) {
				t.Fatal("retry must resend the plaintext body")
			}
		})
	}
}

// Each path passes its own body variable to the send boundary, so each is checked once end to end.
func TestClaudeExecutorUpstreamCompressionAllPaths(t *testing.T) {
	for _, mode := range []string{"execute", "stream", "count_tokens"} {
		t.Run(mode, func(t *testing.T) {
			var recorded []claudeRecordedRequest
			transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				wire, errRead := io.ReadAll(req.Body)
				if errRead != nil {
					t.Fatal(errRead)
				}
				recorded = append(recorded, claudeRecordedRequest{encoding: req.Header.Get("Content-Encoding"), body: wire})
				return &http.Response{StatusCode: http.StatusUnsupportedMediaType, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"type":"error"}`)), Request: req}, nil
			})
			ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", http.RoundTripper(transport))
			auth := &cliproxyauth.Auth{ID: "compression-test", Attributes: map[string]string{"api_key": "sk-ant-oat-compression"}, Metadata: claudeOAuthTestMetadata()}
			request := cliproxyexecutor.Request{Model: "claude-opus-5", Payload: claudeCompressionPayload()}
			options := cliproxyexecutor.Options{Stream: mode == "stream", SourceFormat: sdktranslator.FormatClaude, ResponseFormat: sdktranslator.FormatClaude}
			executor := NewClaudeExecutor(claudeCompressionConfig())
			switch mode {
			case "execute":
				_, _ = executor.Execute(ctx, auth, request, options)
			case "stream":
				_, _ = executor.ExecuteStream(ctx, auth, request, options)
			case "count_tokens":
				_, _ = executor.CountTokens(ctx, auth, request, options)
			}
			if len(recorded) != 2 || recorded[0].encoding != "gzip" || recorded[1].encoding != "" {
				t.Fatalf("got %d requests, want gzip then plaintext", len(recorded))
			}
			if !bytes.Equal(gunzipClaudeTestBody(t, recorded[0].body), recorded[1].body) {
				t.Fatal("gzip body and plaintext retry differ")
			}
		})
	}
}
