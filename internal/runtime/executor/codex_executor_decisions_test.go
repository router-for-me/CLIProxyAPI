package executor

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestCodexDecisionsRejectsStreaming(t *testing.T) {
	for _, mode := range []string{"payload override", "HTTP stream", "WebSocket stream"} {
		t.Run(mode, func(t *testing.T) {
			const model = "gpt-6-luna"
			cfg := &config.Config{}
			cfg.Payload.Override = []config.PayloadRule{{Models: []config.PayloadModelRule{{Name: model}}, Params: map[string]any{"stream": true}}}
			ctx, _ := copilotLoggingTestContext(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
				t.Error("streaming Decisions reached upstream")
				return &http.Response{StatusCode: http.StatusForbidden, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"error":{"message":"unexpected request"}}`))}, nil
			}))
			auth := &cliproxyauth.Auth{Provider: "codex", Metadata: map[string]any{"access_token": "fixture", "decisions_enabled": true}}
			req := cliproxyexecutor.Request{Model: model, Payload: []byte(`{"model":"gpt-6-luna","input":"test","questions":[{"type":"predicate","name":"urgent"}]}`)}
			opts := cliproxyexecutor.Options{SourceFormat: translator.FormatOpenAIDecisions}
			var err error
			switch mode {
			case "payload override":
				_, err = NewCodexExecutor(cfg).Execute(ctx, auth, req, opts)
			case "HTTP stream":
				_, err = NewCodexExecutor(cfg).ExecuteStream(ctx, auth, req, opts)
			case "WebSocket stream":
				upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					t.Error("streaming Decisions attempted a WebSocket connection")
					w.WriteHeader(http.StatusForbidden)
				}))
				defer upstream.Close()
				auth.Attributes = map[string]string{"base_url": upstream.URL}
				_, err = NewCodexWebsocketsExecutor(cfg).ExecuteStream(ctx, auth, req, opts)
			}
			if clienterror.HTTPStatusFromError(err) != http.StatusBadRequest || !strings.Contains(err.Error(), "does not support streaming") {
				t.Fatalf("expected a streaming validation error, got %v", err)
			}
		})
	}
}

func TestCodexDecisionsCapturesUpstreamAttempt(t *testing.T) {
	const token = "private-decisions-test-token"
	const response = `{"error":{"message":"Decisions denied"}}`
	ctx, ginCtx := copilotLoggingTestContext(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusForbidden, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(response)), Request: r}, nil
	}))
	e := NewCodexWebsocketsExecutor(&config.Config{SDKConfig: config.SDKConfig{RequestLog: true}})
	auth := &cliproxyauth.Auth{Provider: "codex", Metadata: map[string]any{"access_token": token, "decisions_enabled": true}}
	req := cliproxyexecutor.Request{Model: "gpt-6-luna", Payload: []byte(`{"input":"log fixture","questions":[{"type":"predicate","name":"urgent"}]}`)}
	_, err := e.Execute(ctx, auth, req, cliproxyexecutor.Options{SourceFormat: translator.FormatOpenAIDecisions})
	if clienterror.HTTPStatusFromError(err) != http.StatusForbidden {
		t.Fatalf("expected upstream denial, got %v", err)
	}
	rawRequest, _ := ginCtx.Get("API_REQUEST")
	requestLog, _ := rawRequest.([]byte)
	if text := string(requestLog); !strings.Contains(text, "https://api.openai.com/v1/decisions") || !strings.Contains(text, "log fixture") || strings.Contains(text, token) {
		t.Fatal("request log is missing Decisions details or contains the bearer token")
	}
	responseLog, _ := readCapturedAPIResponse(ginCtx)
	if text := string(responseLog); !strings.Contains(text, "403") || !strings.Contains(text, response) {
		t.Fatal("response log is missing upstream status or body")
	}
}

func TestCodexDecisionsRejectsUnsupportedSDKOperations(t *testing.T) {
	ctx, _ := copilotLoggingTestContext(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		t.Error("unsupported Decisions operation reached upstream")
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"answers":[]}`)), Request: r}, nil
	}))
	e := NewCodexAutoExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{Provider: "codex", Metadata: map[string]any{"access_token": "fixture", "decisions_enabled": true}}
	req := cliproxyexecutor.Request{Model: "gpt-6-luna", Payload: []byte(`{"model":"gpt-6-luna","input":"test","questions":[{"type":"predicate","name":"urgent"}]}`)}
	opts := cliproxyexecutor.Options{SourceFormat: translator.FormatOpenAIDecisions}
	t.Run("count tokens", func(t *testing.T) {
		_, err := e.CountTokens(ctx, auth, req, opts)
		if clienterror.HTTPStatusFromError(err) != http.StatusBadRequest {
			t.Fatalf("expected a token-count validation error, got %v", err)
		}
	})
	t.Run("response translation", func(t *testing.T) {
		opts := opts
		opts.ResponseFormat = translator.FormatOpenAIResponse
		_, err := e.Execute(ctx, auth, req, opts)
		if clienterror.HTTPStatusFromError(err) != http.StatusBadRequest {
			t.Fatalf("expected a response-format validation error, got %v", err)
		}
	})
}
