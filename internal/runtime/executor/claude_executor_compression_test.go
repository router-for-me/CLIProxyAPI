package executor

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func claudeCompressionConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg, errParse := config.ParseConfigBytes([]byte("config-version: 8\nupstream:\n  claude:\n    upstream-request-compression: true\n"))
	if errParse != nil {
		t.Fatalf("ParseConfigBytes() error = %v", errParse)
	}
	return cfg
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
	defer func() {
		if errClose := reader.Close(); errClose != nil {
			t.Errorf("close gzip reader: %v", errClose)
		}
	}()
	plain, errRead := io.ReadAll(reader)
	if errRead != nil {
		t.Fatalf("gunzip: %v", errRead)
	}
	return plain
}

type claudeRecordedRequest struct {
	encoding      string
	contentLength int64
	body          []byte
}

func TestClaudeUpstreamCompression_RejectionRetry(t *testing.T) {
	for _, tt := range []struct {
		name      string
		status    int
		errorJSON string
		wantCalls int
	}{
		{
			name:      "415",
			status:    http.StatusUnsupportedMediaType,
			errorJSON: `{"type":"error","error":{"type":"invalid_request_error","message":"Content-Encoding br or dcb is not accepted."}}`,
			wantCalls: 2,
		},
		{
			name:      "400-content-encoding",
			status:    http.StatusBadRequest,
			errorJSON: `{"type":"error","error":{"type":"invalid_request_error","message":"Unsupported Content-Encoding \"gzip\""}}`,
			wantCalls: 2,
		},
		{
			name:      "400-request-body-encoding",
			status:    http.StatusBadRequest,
			errorJSON: `{"type":"error","error":{"type":"request_body_encoding_unsupported","message":"unsupported encoding"}}`,
			wantCalls: 2,
		},
		{
			name:      "400-other",
			status:    http.StatusBadRequest,
			errorJSON: `{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long"}}`,
			wantCalls: 1,
		},
		{
			name:      "400-tool-schema-content-encoding-field",
			status:    http.StatusBadRequest,
			errorJSON: `{"type":"error","error":{"type":"invalid_request_error","message":"tools.0.input_schema.properties.content-encoding: invalid schema"}}`,
			wantCalls: 1,
		},
		{
			name:      "400-tool-param-content-encoding-not-supported",
			status:    http.StatusBadRequest,
			errorJSON: `{"type":"error","error":{"type":"invalid_request_error","message":"Tool parameter 'content-encoding' is not supported"}}`,
			wantCalls: 1,
		},
		{
			name:      "400-tool-schema-request-body-encoding",
			status:    http.StatusBadRequest,
			errorJSON: `{"type":"error","error":{"type":"invalid_request_error","message":"tools.0.input_schema.properties.request_body_encoding: invalid schema"}}`,
			wantCalls: 1,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			body := claudeCompressionPayload()
			var recorded []claudeRecordedRequest
			client := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				wire, errRead := io.ReadAll(req.Body)
				if errRead != nil {
					t.Fatal(errRead)
				}
				recorded = append(recorded, claudeRecordedRequest{
					encoding:      req.Header.Get("Content-Encoding"),
					contentLength: req.ContentLength,
					body:          wire,
				})
				if len(recorded) == 1 {
					return &http.Response{
						StatusCode: tt.status,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(tt.errorJSON)),
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader("{}")),
				}, nil
			})}
			req, errNewRequest := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://api.anthropic.com/v1/messages?beta=true", bytes.NewReader(body))
			if errNewRequest != nil {
				t.Fatal(errNewRequest)
			}
			resp, errDo := doClaudeUpstreamRequest(client, req, body, claudeCompressionConfig(t))
			if errDo != nil {
				t.Fatal(errDo)
			}
			defer func() {
				if errClose := resp.Body.Close(); errClose != nil {
					t.Errorf("close response body: %v", errClose)
				}
			}()
			respBody, errRead := io.ReadAll(resp.Body)
			if errRead != nil {
				t.Fatal(errRead)
			}
			if len(recorded) != tt.wantCalls || recorded[0].encoding != "gzip" {
				t.Fatalf("calls=%d first encoding=%q, want %d starting with gzip", len(recorded), recorded[0].encoding, tt.wantCalls)
			}
			if tt.wantCalls == 1 && string(respBody) != tt.errorJSON {
				t.Fatalf("non-retried rejection must reach the caller intact: %s", respBody)
			}
			if tt.wantCalls == 2 && (recorded[1].encoding != "" || !bytes.Equal(recorded[1].body, body)) {
				t.Fatal("retry must resend the plaintext body")
			}
		})
	}
}

// Each Claude request path passes its finalized body to the single send boundary,
// so execute, stream, and count_tokens are verified end to end (including plaintext request logging).
func TestClaudeExecutorUpstreamCompressionAllPaths(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, mode := range []string{"execute", "stream", "count_tokens"} {
		t.Run(mode, func(t *testing.T) {
			var recorded []claudeRecordedRequest
			transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				wire, errRead := io.ReadAll(req.Body)
				if errRead != nil {
					t.Fatal(errRead)
				}
				recorded = append(recorded, claudeRecordedRequest{
					encoding:      req.Header.Get("Content-Encoding"),
					contentLength: req.ContentLength,
					body:          wire,
				})
				return &http.Response{
					StatusCode: http.StatusUnsupportedMediaType,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"type":"error"}`)),
					Request:    req,
				}, nil
			})
			ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
			ctx := context.WithValue(t.Context(), "gin", ginCtx)
			ctx = context.WithValue(ctx, "cliproxy.roundtripper", http.RoundTripper(transport))
			auth := &cliproxyauth.Auth{
				ID:         "compression-test",
				Attributes: map[string]string{"api_key": "sk-ant-oat-compression"},
				Metadata:   claudeOAuthTestMetadata(),
			}
			request := cliproxyexecutor.Request{Model: "claude-opus-5", Payload: claudeCompressionPayload()}
			options := cliproxyexecutor.Options{
				Stream:         mode == "stream",
				SourceFormat:   sdktranslator.FormatClaude,
				ResponseFormat: sdktranslator.FormatClaude,
			}
			executor := NewClaudeExecutor(claudeCompressionConfig(t))
			switch mode {
			case "execute":
				_, _ = executor.Execute(ctx, auth, request, options)
			case "stream":
				_, _ = executor.ExecuteStream(ctx, auth, request, options)
			case "count_tokens":
				_, _ = executor.CountTokens(ctx, auth, request, options)
			}
			if len(recorded) != 2 || recorded[0].encoding != "gzip" || recorded[1].encoding != "" {
				firstEnc := ""
				if len(recorded) > 0 {
					firstEnc = recorded[0].encoding
				}
				t.Fatalf("got %d requests (first encoding=%q), want 2 requests: gzip then plaintext", len(recorded), firstEnc)
			}
			if recorded[0].contentLength != int64(len(recorded[0].body)) {
				t.Fatalf("compressed Content-Length=%d, want %d", recorded[0].contentLength, len(recorded[0].body))
			}
			gunzipped := gunzipClaudeTestBody(t, recorded[0].body)
			if !bytes.Equal(gunzipped, recorded[1].body) {
				t.Fatal("gzip body and plaintext retry differ")
			}
			rawLogged, exists := ginCtx.Get(logging.DeferredAPIRequestContextKey)
			if !exists {
				t.Fatal("expected request log capture in gin context")
			}
			loggedReqs, ok := rawLogged.([]logging.DeferredAPIRequest)
			if !ok || len(loggedReqs) == 0 {
				t.Fatalf("unexpected deferred API request capture: %#v", rawLogged)
			}
			loggedText := string(loggedReqs[0]())
			if !strings.Contains(loggedText, "compressible input") {
				t.Fatalf("request log must keep showing plaintext body, got: %s", loggedText)
			}
			if strings.Contains(loggedText, "Content-Encoding: gzip") {
				t.Fatalf("request log must not record compressed wire header: %s", loggedText)
			}
		})
	}
}

func TestClaudeExecutorUpstreamCompressionDefaultOffAndCustomBaseURL(t *testing.T) {
	for _, tt := range []struct {
		name    string
		enabled bool
		baseURL string
	}{
		{name: "default-off", enabled: false, baseURL: ""},
		{name: "custom-base-url", enabled: true, baseURL: "https://api.kimi.com/coding"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var recorded []claudeRecordedRequest
			transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				wire, errRead := io.ReadAll(req.Body)
				if errRead != nil {
					t.Fatal(errRead)
				}
				recorded = append(recorded, claudeRecordedRequest{
					encoding:      req.Header.Get("Content-Encoding"),
					contentLength: req.ContentLength,
					body:          wire,
				})
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"id":"msg_1","type":"message","role":"assistant","content":[],"model":"claude-opus-5"}`)),
					Request:    req,
				}, nil
			})
			ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", http.RoundTripper(transport))
			attrs := map[string]string{"api_key": "sk-ant-api03-test"}
			if tt.baseURL != "" {
				attrs["base_url"] = tt.baseURL
			}
			auth := &cliproxyauth.Auth{ID: "compression-" + tt.name, Attributes: attrs}
			cfg := &config.Config{Claude: config.ClaudeConfig{UpstreamRequestCompression: tt.enabled}}
			executor := NewClaudeExecutor(cfg)
			_, errExec := executor.Execute(ctx, auth, cliproxyexecutor.Request{
				Model:   "claude-opus-5",
				Payload: claudeCompressionPayload(),
			}, cliproxyexecutor.Options{
				SourceFormat:   sdktranslator.FormatClaude,
				ResponseFormat: sdktranslator.FormatClaude,
			})
			if errExec != nil {
				t.Fatalf("Execute() error = %v", errExec)
			}
			if len(recorded) != 1 || recorded[0].encoding != "" {
				t.Fatalf("got %d calls (encoding=%q), want 1 uncompressed call", len(recorded), recorded[0].encoding)
			}
			if !ojson.ValidBytes(recorded[0].body) {
				t.Fatal("expected plaintext JSON body")
			}
		})
	}
}

func TestClaudeExecutorUpstreamCompressionRunsAfterPayloadConfig(t *testing.T) {
	var recorded []claudeRecordedRequest
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		wire, errRead := io.ReadAll(req.Body)
		if errRead != nil {
			t.Fatal(errRead)
		}
		recorded = append(recorded, claudeRecordedRequest{
			encoding:      req.Header.Get("Content-Encoding"),
			contentLength: req.ContentLength,
			body:          wire,
		})
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"id":"msg_1","type":"message","role":"assistant","content":[],"model":"claude-opus-5"}`)),
			Request:    req,
		}, nil
	})
	ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", http.RoundTripper(transport))
	cfg := claudeCompressionConfig(t)
	cfg.Payload = config.PayloadConfig{
		Override: []config.PayloadRule{
			{
				Models: []config.PayloadModelRule{{Name: "claude-opus-5", Protocol: "claude"}},
				Params: map[string]any{"max_tokens": 999},
			},
		},
	}
	auth := &cliproxyauth.Auth{
		ID:         "compression-payload-order",
		Attributes: map[string]string{"api_key": "sk-ant-oat-compression"},
		Metadata:   claudeOAuthTestMetadata(),
	}
	executor := NewClaudeExecutor(cfg)
	_, errExec := executor.Execute(ctx, auth, cliproxyexecutor.Request{
		Model:   "claude-opus-5",
		Payload: claudeCompressionPayload(),
	}, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatClaude,
		ResponseFormat: sdktranslator.FormatClaude,
	})
	if errExec != nil {
		t.Fatalf("Execute() error = %v", errExec)
	}
	if len(recorded) != 1 || recorded[0].encoding != "gzip" {
		t.Fatalf("got %d calls (encoding=%q), want 1 gzip call", len(recorded), recorded[0].encoding)
	}
	gunzipped := gunzipClaudeTestBody(t, recorded[0].body)
	if got := ojson.GetBytes(gunzipped, "max_tokens").Int(); got != 999 {
		t.Fatalf("gunzipped max_tokens = %d, want 999 from payload override", got)
	}
}
