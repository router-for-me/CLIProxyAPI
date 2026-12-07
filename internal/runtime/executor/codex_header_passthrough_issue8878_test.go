package executor

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func collectHeaderCaseInsensitive(headers http.Header, key string) (int, []string) {
	keyCount := 0
	var values []string
	for k, vals := range headers {
		if strings.EqualFold(k, key) {
			keyCount++
			values = append(values, vals...)
		}
	}
	return keyCount, values
}

func TestCodexHTTPHeaderPassthrough_Issue8878(t *testing.T) {
	completed := `{"type":"response.completed","response":{"id":"resp_8878","object":"response","status":"completed","model":"gpt-5.6-sol","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`

	for _, disableCloaking := range []bool{false, true} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("disable_cloaking=%t/stream=%t", disableCloaking, stream), func(t *testing.T) {
				captured := make(chan http.Header, 1)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.ReadAll(r.Body)
					captured <- r.Header.Clone()
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, "data: "+completed+"\n\n")
				}))
				defer server.Close()

				cfg := &config.Config{
					Codex: config.CodexConfig{DisableCodexCloaking: disableCloaking},
				}
				exec := NewCodexExecutor(cfg)
				auth := codexOAuthTestAuth(server.URL)
				clientHeaders := http.Header{
					"Thread-Id":                     []string{"thread-8878"},
					"X-Client-Request-Id":           []string{"req-8878"},
					"X-Codex-Window-Id":             []string{"win-8878:0"},
					"X-Codex-Turn-Metadata":         []string{`{"turn_id":"turn-8878"}`},
					"X-Codex-Beta-Features":         []string{"responses_websockets,multi_agent"},
					"Version":                       []string{"0.174.0"},
					"X-Codex-Exclude":               []string{"reasoning_encrypted", "internal_meta"},
					"X-Codex-Exclude-Stream-Fields": []string{"obfuscation", "logprobs"},
				}
				req := cliproxyexecutor.Request{
					Model:   "gpt-5.6-sol",
					Payload: []byte(`{"model":"gpt-5.6-sol","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]}]}`),
				}
				opts := cliproxyexecutor.Options{
					SourceFormat: sdktranslator.FormatOpenAIResponse,
					Headers:      clientHeaders,
					Stream:       stream,
				}

				if stream {
					res, errStream := exec.ExecuteStream(context.Background(), auth, req, opts)
					if errStream != nil {
						t.Fatalf("ExecuteStream() error = %v", errStream)
					}
					for chunk := range res.Chunks {
						if chunk.Err != nil {
							t.Fatalf("ExecuteStream() chunk error = %v", chunk.Err)
						}
					}
				} else {
					if _, errExec := exec.Execute(context.Background(), auth, req, opts); errExec != nil {
						t.Fatalf("Execute() error = %v", errExec)
					}
				}

				got := <-captured
				wantSingleHeaders := map[string]string{
					"Thread-Id":             "thread-8878",
					"X-Client-Request-Id":   "req-8878",
					"X-Codex-Window-Id":     "win-8878:0",
					"X-Codex-Turn-Metadata": `{"turn_id":"turn-8878"}`,
					"X-Codex-Beta-Features": "responses_websockets,multi_agent",
					"Version":               "0.174.0",
				}
				for key, want := range wantSingleHeaders {
					if val := got.Get(key); val != want {
						t.Errorf("upstream header %s = %q, want %q", key, val, want)
					}
				}
				wantMultiHeaders := map[string][]string{
					"X-Codex-Exclude":               {"reasoning_encrypted", "internal_meta"},
					"X-Codex-Exclude-Stream-Fields": {"obfuscation", "logprobs"},
				}
				for key, want := range wantMultiHeaders {
					if vals := got.Values(key); !slices.Equal(vals, want) {
						t.Errorf("upstream header %s = %q, want %q", key, vals, want)
					}
				}
			})
		}
	}

	t.Run("non_canonical_keys_multi_value_and_blank_values", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodPost, "https://example.com/responses", nil)
		if err != nil {
			t.Fatalf("NewRequest() error = %v", err)
		}
		clientHeaders := http.Header{
			"x-codex-beta-features":         []string{"  responses_websockets  "},
			"X-Codex-Exclude":               []string{"canonical_first"},
			"X-CODEX-EXCLUDE":               []string{"upper_second"},
			"x-codex-exclude":               []string{"  lower_third  ", "   ", "lower_fourth"},
			"x-codex-exclude-stream-fields": []string{"   ", ""},
		}
		applyCodexHeaders(req, nil, "oauth-token", true, nil, clientHeaders)

		if got := req.Header.Get("X-Codex-Beta-Features"); got != "responses_websockets" {
			t.Errorf("X-Codex-Beta-Features = %q, want %q", got, "responses_websockets")
		}
		wantExclude := []string{"canonical_first", "upper_second", "lower_third", "lower_fourth"}
		if keyCount, vals := collectHeaderCaseInsensitive(req.Header, "X-Codex-Exclude"); keyCount != 1 || !slices.Equal(vals, wantExclude) {
			t.Errorf("X-Codex-Exclude keys=%d values=%q, want 1 canonical key with %q", keyCount, vals, wantExclude)
		}
		if keyCount, vals := collectHeaderCaseInsensitive(req.Header, "X-Codex-Exclude-Stream-Fields"); keyCount != 0 || len(vals) != 0 {
			t.Errorf("X-Codex-Exclude-Stream-Fields present with keys=%d values=%q, want absent", keyCount, vals)
		}
	})

	t.Run("blank_beta_features_not_forwarded", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodPost, "https://example.com/responses", nil)
		if err != nil {
			t.Fatalf("NewRequest() error = %v", err)
		}
		clientHeaders := http.Header{
			"X-Codex-Beta-Features": []string{"   "},
		}
		applyCodexHeaders(req, nil, "oauth-token", true, nil, clientHeaders)

		if keyCount, vals := collectHeaderCaseInsensitive(req.Header, "X-Codex-Beta-Features"); keyCount != 0 || len(vals) != 0 {
			t.Errorf("X-Codex-Beta-Features present with keys=%d values=%q, want absent", keyCount, vals)
		}
	})

	t.Run("does_not_inject_when_absent", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodPost, "https://example.com/responses", nil)
		if err != nil {
			t.Fatalf("NewRequest() error = %v", err)
		}
		applyCodexHeaders(req, nil, "oauth-token", true, nil)

		for _, key := range []string{"X-Codex-Exclude", "X-Codex-Exclude-Stream-Fields"} {
			if keyCount, vals := collectHeaderCaseInsensitive(req.Header, key); keyCount != 0 || len(vals) != 0 {
				t.Errorf("%s present with keys=%d values=%q, want absent", key, keyCount, vals)
			}
		}
	})

	t.Run("operator_header_override_takes_precedence", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodPost, "https://example.com/responses", nil)
		if err != nil {
			t.Fatalf("NewRequest() error = %v", err)
		}
		auth := &cliproxyauth.Auth{
			Provider: "codex",
			Attributes: map[string]string{
				"header:X-Codex-Exclude": "operator_override",
			},
			Metadata: map[string]any{"email": "user@example.com"},
		}
		clientHeaders := http.Header{
			"x-codex-exclude":               []string{"client_a", "client_b"},
			"X-Codex-Exclude-Stream-Fields": []string{"stream_a", "stream_b"},
		}
		applyCodexHeaders(req, auth, "oauth-token", true, nil, clientHeaders)

		if keyCount, vals := collectHeaderCaseInsensitive(req.Header, "X-Codex-Exclude"); keyCount != 1 || !slices.Equal(vals, []string{"operator_override"}) {
			t.Errorf("X-Codex-Exclude keys=%d values=%q, want 1 key with [%q]", keyCount, vals, "operator_override")
		}
		if vals := req.Header.Values("X-Codex-Exclude-Stream-Fields"); !slices.Equal(vals, []string{"stream_a", "stream_b"}) {
			t.Errorf("X-Codex-Exclude-Stream-Fields = %q, want %q", vals, []string{"stream_a", "stream_b"})
		}
	})

	t.Run("siwc_does_not_forward_codex_exclude_headers", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodPost, "https://api.openai.com/v1/responses", nil)
		if err != nil {
			t.Fatalf("NewRequest() error = %v", err)
		}
		clientHeaders := http.Header{
			"Thread-Id":                     []string{"thread-siwc"},
			"X-Codex-Window-Id":             []string{"win-siwc"},
			"X-Codex-Exclude":               []string{"field_a", "field_b"},
			"X-Codex-Exclude-Stream-Fields": []string{"stream_a"},
		}
		applyCodexHeadersWithSIWC(req, nil, true, "siwc-token", true, nil, clientHeaders)

		for _, key := range []string{"Thread-Id", "X-Codex-Window-Id", "X-Codex-Exclude", "X-Codex-Exclude-Stream-Fields"} {
			if keyCount, vals := collectHeaderCaseInsensitive(req.Header, key); keyCount != 0 || len(vals) != 0 {
				t.Errorf("SIWC unexpectedly forwarded %s keys=%d values=%q", key, keyCount, vals)
			}
		}
	})
}

func TestCodexWebsocketHeaderPassthrough_Issue8878(t *testing.T) {
	for _, disableCloaking := range []bool{false, true} {
		for _, nativeRequest := range []bool{false, true} {
			t.Run(fmt.Sprintf("disable_cloaking=%t/native=%t", disableCloaking, nativeRequest), func(t *testing.T) {
				cfg := &config.Config{
					Codex: config.CodexConfig{DisableCodexCloaking: disableCloaking},
				}
				auth := &cliproxyauth.Auth{
					Provider: "codex",
					Metadata: map[string]any{"email": "user@example.com"},
				}
				clientHeaders := http.Header{
					"Thread-Id":                     []string{"thread-ws-8878"},
					"X-Client-Request-Id":           []string{"req-ws-8878"},
					"X-Codex-Window-Id":             []string{"win-ws-8878:0"},
					"X-Codex-Turn-Metadata":         []string{`{"turn_id":"turn-ws-8878"}`},
					"x-codex-beta-features":         []string{"responses_websockets,multi_agent"},
					"Version":                       []string{"0.174.0"},
					"X-Codex-Exclude":               []string{"reasoning_encrypted", "internal_meta"},
					"X-Codex-Exclude-Stream-Fields": []string{"obfuscation", "logprobs"},
				}

				got := applyCodexWebsocketHeaders(context.Background(), http.Header{}, auth, "oauth-token", cfg, nativeRequest, clientHeaders)

				wantSingleHeaders := map[string]string{
					"Thread-Id":             "thread-ws-8878",
					"X-Client-Request-Id":   "req-ws-8878",
					"X-Codex-Window-Id":     "win-ws-8878:0",
					"X-Codex-Turn-Metadata": `{"turn_id":"turn-ws-8878"}`,
					"X-Codex-Beta-Features": "responses_websockets,multi_agent",
					"Version":               "0.174.0",
				}
				for key, want := range wantSingleHeaders {
					if val := got.Get(key); val != want {
						t.Errorf("ws header %s = %q, want %q", key, val, want)
					}
				}
				wantMultiHeaders := map[string][]string{
					"X-Codex-Exclude":               {"reasoning_encrypted", "internal_meta"},
					"X-Codex-Exclude-Stream-Fields": {"obfuscation", "logprobs"},
				}
				for key, want := range wantMultiHeaders {
					if vals := got.Values(key); !slices.Equal(vals, want) {
						t.Errorf("ws header %s = %q, want %q", key, vals, want)
					}
				}
			})
		}
	}

	t.Run("native_disable_cloaking_canonicalizes_and_honors_operator_overrides", func(t *testing.T) {
		cfg := &config.Config{
			Codex: config.CodexConfig{DisableCodexCloaking: true},
		}
		auth := &cliproxyauth.Auth{
			Provider: "codex",
			Attributes: map[string]string{
				"header:Thread-Id":         "override-thread",
				"header:X-Codex-Window-Id": "override-window",
				"header:X-Codex-Exclude":   "override-exclude",
			},
			Metadata: map[string]any{"email": "user@example.com"},
		}
		clientHeaders := http.Header{
			"thread-id":         []string{"client-lower-thread"},
			"x-codex-window-id": []string{"client-lower-window"},
			"x-codex-exclude":   []string{"client-a", "client-b"},
		}

		got := applyCodexWebsocketHeaders(context.Background(), http.Header{}, auth, "oauth-token", cfg, true, clientHeaders)

		for key, want := range map[string]string{
			"Thread-Id":         "override-thread",
			"X-Codex-Window-Id": "override-window",
			"X-Codex-Exclude":   "override-exclude",
		} {
			keyCount, vals := collectHeaderCaseInsensitive(got, key)
			if keyCount != 1 || !slices.Equal(vals, []string{want}) {
				t.Errorf("%s keys=%d values=%q, want 1 canonical key with [%q]", key, keyCount, vals, want)
			}
		}
	})

	t.Run("execute_stream_handshake_forwards_headers", func(t *testing.T) {
		completed := `{"type":"response.completed","response":{"id":"resp_ws_8878","object":"response","status":"completed","model":"gpt-5.6-sol","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`
		captured := make(chan http.Header, 1)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			captured <- r.Header.Clone()
			upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
			conn, errUpgrade := upgrader.Upgrade(w, r, nil)
			if errUpgrade != nil {
				t.Errorf("Upgrade() error = %v", errUpgrade)
				return
			}
			defer func() {
				if errClose := conn.Close(); errClose != nil {
					t.Errorf("conn.Close() error = %v", errClose)
				}
			}()
			if _, _, errRead := conn.ReadMessage(); errRead != nil {
				t.Errorf("ReadMessage() error = %v", errRead)
				return
			}
			if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(completed)); errWrite != nil {
				t.Errorf("WriteMessage() error = %v", errWrite)
			}
		}))
		defer server.Close()

		exec := NewCodexWebsocketsExecutor(&config.Config{})
		auth := codexOAuthTestAuth(server.URL)
		clientHeaders := http.Header{
			"Thread-Id":                     []string{"thread-ws-live"},
			"X-Codex-Window-Id":             []string{"win-ws-live:1"},
			"X-Codex-Exclude":               []string{"exclude_a", "exclude_b"},
			"X-Codex-Exclude-Stream-Fields": []string{"stream_a", "stream_b"},
		}
		req := cliproxyexecutor.Request{
			Model:   "gpt-5.6-sol",
			Payload: []byte(`{"model":"gpt-5.6-sol","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]}]}`),
		}
		opts := cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatOpenAIResponse,
			Headers:      clientHeaders,
			Stream:       true,
		}
		res, errStream := exec.ExecuteStream(context.Background(), auth, req, opts)
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		for chunk := range res.Chunks {
			if chunk.Err != nil {
				t.Fatalf("ExecuteStream() chunk error = %v", chunk.Err)
			}
		}

		got := <-captured
		for key, want := range map[string]string{
			"Thread-Id":         "thread-ws-live",
			"X-Codex-Window-Id": "win-ws-live:1",
		} {
			if val := got.Get(key); val != want {
				t.Errorf("ws handshake header %s = %q, want %q", key, val, want)
			}
		}
		for key, want := range map[string][]string{
			"X-Codex-Exclude":               {"exclude_a", "exclude_b"},
			"X-Codex-Exclude-Stream-Fields": {"stream_a", "stream_b"},
		} {
			if vals := got.Values(key); !slices.Equal(vals, want) {
				t.Errorf("ws handshake header %s = %q, want %q", key, vals, want)
			}
		}
	})

	for _, disableCloaking := range []bool{false, true} {
		for _, nativeRequest := range []bool{false, true} {
			t.Run(fmt.Sprintf("does_not_inject_when_absent_or_blank/disable_cloaking=%t/native=%t", disableCloaking, nativeRequest), func(t *testing.T) {
				cfg := &config.Config{
					Codex: config.CodexConfig{DisableCodexCloaking: disableCloaking},
				}
				auth := &cliproxyauth.Auth{
					Provider: "codex",
					Metadata: map[string]any{"email": "user@example.com"},
				}
				clientHeaders := http.Header{
					"x-codex-window-id":             []string{"  "},
					"thread-id":                     []string{"   "},
					"x-codex-exclude":               []string{"\t", "  "},
					"x-codex-exclude-stream-fields": []string{""},
				}
				got := applyCodexWebsocketHeaders(context.Background(), http.Header{}, auth, "oauth-token", cfg, nativeRequest, clientHeaders)
				for _, key := range []string{"Thread-Id", "X-Codex-Window-Id", "X-Codex-Exclude", "X-Codex-Exclude-Stream-Fields"} {
					if keyCount, vals := collectHeaderCaseInsensitive(got, key); keyCount != 0 || len(vals) != 0 {
						t.Errorf("%s present with keys=%d values=%q, want absent", key, keyCount, vals)
					}
				}
			})
		}
	}

	t.Run("siwc_does_not_forward_codex_exclude_headers", func(t *testing.T) {
		auth := &cliproxyauth.Auth{
			Provider: "codex",
			Metadata: map[string]any{
				"type":     "codex",
				"use_siwc": true,
			},
		}
		clientHeaders := http.Header{
			"Thread-Id":                     []string{"thread-siwc"},
			"X-Codex-Window-Id":             []string{"win-siwc"},
			"X-Codex-Exclude":               []string{"field_a", "field_b"},
			"X-Codex-Exclude-Stream-Fields": []string{"stream_a"},
		}
		got := applyCodexWebsocketHeaders(context.Background(), http.Header{}, auth, "siwc-token", nil, true, clientHeaders)
		if gotUA := got.Get("User-Agent"); gotUA != codexSIWCUserAgent(nil) {
			t.Fatalf("SIWC ws User-Agent = %q, want %q (SIWC branch must be active)", gotUA, codexSIWCUserAgent(nil))
		}
		for _, key := range []string{"Thread-Id", "X-Codex-Window-Id", "X-Codex-Exclude", "X-Codex-Exclude-Stream-Fields"} {
			if keyCount, vals := collectHeaderCaseInsensitive(got, key); keyCount != 0 || len(vals) != 0 {
				t.Errorf("SIWC ws unexpectedly forwarded %s keys=%d values=%q", key, keyCount, vals)
			}
		}
	})
}
