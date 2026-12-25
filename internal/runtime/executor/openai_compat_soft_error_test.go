package executor

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestOpenAICompatSoftErrorNonStream(t *testing.T) {
	tests := []struct {
		name       string
		enabled    bool
		body       string
		wantErr    bool
		wantStatus int
	}{
		{
			name:       "error code 503 fails over when enabled",
			enabled:    true,
			body:       `{"error":{"message":"overloaded","code":503}}`,
			wantErr:    true,
			wantStatus: http.StatusServiceUnavailable,
		},
		{
			name:    "error code 503 passed through when disabled (default)",
			enabled: false,
			body:    `{"error":{"message":"overloaded","code":503}}`,
			wantErr: false,
		},
		{
			name:       "type error envelope detected when enabled",
			enabled:    true,
			body:       `{"type":"error","error":{"type":"overloaded_error","message":"busy"}}`,
			wantErr:    true,
			wantStatus: http.StatusBadGateway,
		},
		{
			name:    "normal completion not flagged when enabled",
			enabled: true,
			body:    `{"id":"chatcmpl-1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`,
			wantErr: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()

			cfg := &config.Config{
				Routing: config.RoutingConfig{
					DetectHTTP200SoftErrors: tc.enabled,
				},
			}
			exec := NewOpenAICompatExecutor("openai-compat", cfg)
			auth := &cliproxyauth.Auth{
				ID:       "auth-1",
				Provider: "openai-compat",
				Attributes: map[string]string{
					"base_url": server.URL,
					"api_key":  "sk-test",
				},
			}
			req := cliproxyexecutor.Request{
				Model:   "gpt-test",
				Payload: []byte(`{"model":"gpt-test","messages":[{"role":"user","content":"hi"}]}`),
			}
			opts := cliproxyexecutor.Options{
				SourceFormat: sdktranslator.FormatOpenAI,
			}

			resp, err := exec.Execute(context.Background(), auth, req, opts)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error status %d, got nil (payload=%s)", tc.wantStatus, string(resp.Payload))
				}
				var se statusErr
				if !errors.As(err, &se) {
					t.Fatalf("expected statusErr, got %T: %v", err, err)
				}
				if se.code != tc.wantStatus {
					t.Fatalf("statusErr.code = %d, want %d", se.code, tc.wantStatus)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(resp.Payload) == 0 {
				t.Fatal("expected non-empty response payload")
			}
		})
	}
}

func TestOpenAICompatSoftErrorStream(t *testing.T) {
	t.Run("role-only usage-only DONE rejected pre-commit when enabled", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprint(w, "data: {\"id\":\"1\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"}}]}\n\n")
			_, _ = fmt.Fprint(w, "data: {\"id\":\"1\",\"choices\":[],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":0,\"total_tokens\":3}}\n\n")
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		}))
		defer server.Close()

		cfg := &config.Config{
			Routing: config.RoutingConfig{
				DetectHTTP200SoftErrors: true,
			},
		}
		exec := NewOpenAICompatExecutor("openai-compat", cfg)
		auth := &cliproxyauth.Auth{
			ID:       "auth-1",
			Provider: "openai-compat",
			Attributes: map[string]string{
				"base_url": server.URL,
				"api_key":  "sk-test",
			},
		}
		req := cliproxyexecutor.Request{
			Model:   "gpt-test",
			Payload: []byte(`{"model":"gpt-test","stream":true,"messages":[{"role":"user","content":"hi"}]}`),
		}
		opts := cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatOpenAI,
			Stream:       true,
		}

		res, err := exec.ExecuteStream(context.Background(), auth, req, opts)
		if err != nil {
			t.Fatalf("ExecuteStream returned unexpected sync error: %v", err)
		}

		var payloads int
		var gotErr error
		for chunk := range res.Chunks {
			if len(chunk.Payload) > 0 {
				payloads++
			}
			if chunk.Err != nil {
				gotErr = chunk.Err
			}
		}
		if payloads != 0 {
			t.Fatalf("expected 0 payload chunks before pre-commit rejection, got %d", payloads)
		}
		if gotErr == nil {
			t.Fatal("expected pre-commit stream error, got nil")
		}
		var se statusErr
		if !errors.As(gotErr, &se) {
			t.Fatalf("expected statusErr, got %T: %v", gotErr, gotErr)
		}
		if se.code != http.StatusBadGateway {
			t.Fatalf("statusErr.code = %d, want %d", se.code, http.StatusBadGateway)
		}
	})

	t.Run("content chunk commits stream then subsequent error does not drop payloads", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprint(w, "data: {\"id\":\"1\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"}}]}\n\n")
			_, _ = fmt.Fprint(w, "data: {\"id\":\"1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"}}]}\n\n")
			_, _ = fmt.Fprint(w, "data: {\"error\":{\"message\":\"mid-stream failure\",\"code\":503}}\n\n")
		}))
		defer server.Close()

		cfg := &config.Config{
			Routing: config.RoutingConfig{
				DetectHTTP200SoftErrors: true,
			},
		}
		exec := NewOpenAICompatExecutor("openai-compat", cfg)
		auth := &cliproxyauth.Auth{
			ID:       "auth-1",
			Provider: "openai-compat",
			Attributes: map[string]string{
				"base_url": server.URL,
				"api_key":  "sk-test",
			},
		}
		req := cliproxyexecutor.Request{
			Model:   "gpt-test",
			Payload: []byte(`{"model":"gpt-test","stream":true,"messages":[{"role":"user","content":"hi"}]}`),
		}
		opts := cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatOpenAI,
			Stream:       true,
		}

		res, err := exec.ExecuteStream(context.Background(), auth, req, opts)
		if err != nil {
			t.Fatalf("ExecuteStream returned unexpected sync error: %v", err)
		}

		var payloads int
		var gotErr error
		for chunk := range res.Chunks {
			if len(chunk.Payload) > 0 {
				payloads++
			}
			if chunk.Err != nil {
				gotErr = chunk.Err
			}
		}
		if payloads < 2 {
			t.Fatalf("expected buffered role chunk and content chunk to be delivered, got %d payloads", payloads)
		}
		if gotErr == nil {
			t.Fatal("expected post-commit stream error to still be reported")
		}
	})
}
