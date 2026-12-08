package executor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	internalcache "github.com/router-for-me/CLIProxyAPI/v8/internal/cache"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestIssue8865_CleanEOFFinalizeShellRoutesThroughEmitTranslatedPayload(t *testing.T) {
	tests := []struct {
		name   string
		format sdktranslator.Format
		sse    string
	}{
		{
			name:   "gemini_metadata_only_shell_skips_empty_chunk",
			format: sdktranslator.FormatGemini,
			sse:    "data: " + `{"traceId":"trace-8865-gemini","metadata":{}}` + "\n\n",
		},
		{
			name:   "claude_output_token_shell_skips_empty_chunk",
			format: sdktranslator.FormatClaude,
			sse:    "data: " + `{"response":{"usage_metadata":{"candidates_token_count":1}}}` + "\n\n",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.ReadAll(r.Body)
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, tc.sse)
			}))
			defer server.Close()

			auth := &cliproxyauth.Auth{
				ID:       "ag-8865-shell-" + tc.name,
				Provider: "antigravity",
				Metadata: map[string]any{
					"access_token": "token-8865",
					"expired":      time.Now().Add(24 * time.Hour).Format(time.RFC3339),
					"project_id":   "project-8865",
				},
				Attributes: map[string]string{"base_url": server.URL},
			}
			exec := NewAntigravityExecutor(&config.Config{})
			res, errStream := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
				Model:   "gemini-4-hydrogen",
				Payload: issue7513RequestPayload(tc.format, "gemini-4-hydrogen", true),
			}, cliproxyexecutor.Options{
				SourceFormat:   tc.format,
				ResponseFormat: tc.format,
				Stream:         true,
			})
			if errStream != nil {
				t.Fatalf("ExecuteStream() error = %v", errStream)
			}

			var emptyChunks int
			for chunk := range res.Chunks {
				if chunk.Err != nil {
					t.Fatalf("unexpected stream error: %v", chunk.Err)
				}
				if len(chunk.Payload) == 0 {
					emptyChunks++
				}
			}
			if emptyChunks != 0 {
				t.Fatalf("emitted %d empty payload chunk(s) from Finalize shell flush, want 0", emptyChunks)
			}
		})
	}
}

func TestIssue8865_FinalizeSyntheticMaxTokensRespectsZeroOutputAndAbnormalGuards(t *testing.T) {
	const budgetExhaustedBody = `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"max_output_tokens has already been exhausted"}}`

	t.Run("leg1_abnormal_finish_without_usage_then_continuation_budget_exhausted_fails_502", func(t *testing.T) {
		internalcache.ClearAntigravityReasoningReplayCache()
		t.Cleanup(internalcache.ClearAntigravityReasoningReplayCache)
		_ = installFakeTPUSleeper(t, nil)

		var reqCount atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			if reqCount.Add(1) == 1 {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, "data: "+
					`{"response":{"candidates":[{"content":{"role":"model","parts":[]},"finishReason":"MALFORMED_FUNCTION_CALL"}]}}`+"\n\n")
				_, _ = io.WriteString(w, "data: "+
					`{"response":{"candidates":[{"finishReason":"CONTINUATION","continuationToken":"tok-abn-1"}]}}`+"\n\n")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, budgetExhaustedBody)
		}))
		defer server.Close()

		auth := &cliproxyauth.Auth{
			ID:       "ag-8865-abn-leg1",
			Provider: "antigravity",
			Metadata: map[string]any{
				"access_token": "token-8865",
				"expired":      time.Now().Add(24 * time.Hour).Format(time.RFC3339),
				"project_id":   "project-8865",
			},
			Attributes: map[string]string{"base_url": server.URL},
		}
		capture := &malformedFunctionCallUsageCapture{authID: auth.ID, records: make(chan usage.Record, 1)}
		usage.RegisterNamedPlugin(t.Name(), capture)
		t.Cleanup(func() {
			usage.RegisterNamedPlugin(t.Name(), malformedFunctionCallUsageNoop{})
		})

		reqPayload := issue7513RequestPayload(sdktranslator.FormatOpenAI, "gemini-4-hydrogen", true)
		execReq := cliproxyexecutor.Request{
			Model:   "gemini-4-hydrogen",
			Payload: reqPayload,
		}
		execOpts := cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatOpenAI,
			ResponseFormat: sdktranslator.FormatOpenAI,
			Stream:         true,
			Headers:        http.Header{"Session-Id": []string{"sess-8865-abn-leg1"}},
		}
		scopeCtx := internalcache.WithSignatureCacheScope(context.Background(), antigravitySignatureCacheScope(auth))
		replayScope := antigravityReasoningReplayScopeFromRequest(scopeCtx, "gemini-4-hydrogen", execReq, execOpts, reqPayload)
		if !replayScope.valid() {
			t.Fatal("expected valid replayScope for OpenAI format")
		}
		existingSentinel := []byte(`{"type":"thought_signature","thoughtSignature":"` + issue4959GeminiThoughtSignature() + `","contentIndex":1,"partIndex":0}`)
		if !internalcache.CacheAntigravityReasoningReplayItems(replayScope.modelName, replayScope.sessionKey, [][]byte{existingSentinel}) {
			t.Fatal("failed to seed existing replay sentinel item")
		}
		seededItems, okSeeded := internalcache.GetAntigravityReasoningReplayItems(replayScope.modelName, replayScope.sessionKey)
		if !okSeeded || len(seededItems) != 1 {
			t.Fatalf("expected 1 seeded replay item, got ok=%v items=%q", okSeeded, seededItems)
		}

		exec := NewAntigravityExecutor(&config.Config{})
		res, errStream := exec.ExecuteStream(context.Background(), auth, execReq, execOpts)
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}

		var emitted [][]byte
		var gotErr error
		for chunk := range res.Chunks {
			if chunk.Err != nil {
				gotErr = chunk.Err
				continue
			}
			if len(bytes.TrimSpace(chunk.Payload)) > 0 {
				emitted = append(emitted, bytes.Clone(chunk.Payload))
			}
		}
		if len(emitted) != 0 {
			t.Fatalf("emitted %d payload chunk(s) on abnormal finish, want 0: %q", len(emitted), emitted)
		}
		var sErr statusErr
		if !errors.As(gotErr, &sErr) || sErr.StatusCode() != http.StatusBadGateway {
			t.Fatalf("stream error = %#v, want 502 statusErr", gotErr)
		}
		if !strings.Contains(sErr.Error(), "MALFORMED_FUNCTION_CALL") {
			t.Fatalf("stream error = %q, want MALFORMED_FUNCTION_CALL", sErr.Error())
		}

		var rec usage.Record
		select {
		case rec = <-capture.records:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for usage record")
		}
		if !rec.Failed {
			t.Fatalf("usage record Failed = false, want true; rec=%+v", rec)
		}
		items, ok := internalcache.GetAntigravityReasoningReplayItems(replayScope.modelName, replayScope.sessionKey)
		if !ok || len(items) != 1 || !bytes.Equal(items[0], seededItems[0]) {
			t.Fatalf("expected existing replay sentinel preserved for scope (%q, %q), got ok=%v items=%q want=%q", replayScope.modelName, replayScope.sessionKey, ok, items, seededItems)
		}
	})

	t.Run("leg2_inband_abnormal_finish_without_usage_then_inband_budget_exhausted_fails_502", func(t *testing.T) {
		internalcache.ClearAntigravityReasoningReplayCache()
		t.Cleanup(internalcache.ClearAntigravityReasoningReplayCache)
		_ = installFakeTPUSleeper(t, nil)

		var reqCount atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if reqCount.Add(1) == 1 {
				_, _ = io.WriteString(w, "data: "+
					`{"response":{"candidates":[{"finishReason":"CONTINUATION","continuationToken":"tok-abn-2"}]}}`+"\n\n")
				return
			}
			_, _ = io.WriteString(w, "data: "+
				`{"response":{"candidates":[{"content":{"role":"model","parts":[]},"finishReason":"MALFORMED_FUNCTION_CALL"}]}}`+"\n\n")
			_, _ = io.WriteString(w, "data: "+budgetExhaustedBody+"\n\n")
		}))
		defer server.Close()

		auth := &cliproxyauth.Auth{
			ID:       "ag-8865-abn-leg2",
			Provider: "antigravity",
			Metadata: map[string]any{
				"access_token": "token-8865",
				"expired":      time.Now().Add(24 * time.Hour).Format(time.RFC3339),
				"project_id":   "project-8865",
			},
			Attributes: map[string]string{"base_url": server.URL},
		}
		capture := &malformedFunctionCallUsageCapture{authID: auth.ID, records: make(chan usage.Record, 1)}
		usage.RegisterNamedPlugin(t.Name(), capture)
		t.Cleanup(func() {
			usage.RegisterNamedPlugin(t.Name(), malformedFunctionCallUsageNoop{})
		})

		reqPayload := issue7513RequestPayload(sdktranslator.FormatOpenAI, "gemini-4-hydrogen", true)
		execReq := cliproxyexecutor.Request{
			Model:   "gemini-4-hydrogen",
			Payload: reqPayload,
		}
		execOpts := cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatOpenAI,
			ResponseFormat: sdktranslator.FormatOpenAI,
			Stream:         true,
			Headers:        http.Header{"Session-Id": []string{"sess-8865-abn-leg2"}},
		}
		scopeCtx := internalcache.WithSignatureCacheScope(context.Background(), antigravitySignatureCacheScope(auth))
		replayScope := antigravityReasoningReplayScopeFromRequest(scopeCtx, "gemini-4-hydrogen", execReq, execOpts, reqPayload)
		if !replayScope.valid() {
			t.Fatal("expected valid replayScope for OpenAI format")
		}
		existingSentinel := []byte(`{"type":"thought_signature","thoughtSignature":"` + issue4959GeminiThoughtSignature() + `","contentIndex":1,"partIndex":0}`)
		if !internalcache.CacheAntigravityReasoningReplayItems(replayScope.modelName, replayScope.sessionKey, [][]byte{existingSentinel}) {
			t.Fatal("failed to seed existing replay sentinel item")
		}
		seededItems, okSeeded := internalcache.GetAntigravityReasoningReplayItems(replayScope.modelName, replayScope.sessionKey)
		if !okSeeded || len(seededItems) != 1 {
			t.Fatalf("expected 1 seeded replay item, got ok=%v items=%q", okSeeded, seededItems)
		}

		exec := NewAntigravityExecutor(&config.Config{})
		res, errStream := exec.ExecuteStream(context.Background(), auth, execReq, execOpts)
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}

		var emitted [][]byte
		var gotErr error
		for chunk := range res.Chunks {
			if chunk.Err != nil {
				gotErr = chunk.Err
				continue
			}
			if len(bytes.TrimSpace(chunk.Payload)) > 0 {
				emitted = append(emitted, bytes.Clone(chunk.Payload))
			}
		}
		if len(emitted) != 0 {
			t.Fatalf("emitted %d payload chunk(s) on leg2 abnormal finish, want 0: %q", len(emitted), emitted)
		}
		var sErr statusErr
		if !errors.As(gotErr, &sErr) || sErr.StatusCode() != http.StatusBadGateway {
			t.Fatalf("stream error = %#v, want 502 statusErr", gotErr)
		}
		if !strings.Contains(sErr.Error(), "MALFORMED_FUNCTION_CALL") {
			t.Fatalf("stream error = %q, want MALFORMED_FUNCTION_CALL", sErr.Error())
		}

		var rec usage.Record
		select {
		case rec = <-capture.records:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for usage record")
		}
		if !rec.Failed {
			t.Fatalf("usage record Failed = false, want true; rec=%+v", rec)
		}
		items, ok := internalcache.GetAntigravityReasoningReplayItems(replayScope.modelName, replayScope.sessionKey)
		if !ok || len(items) != 1 || !bytes.Equal(items[0], seededItems[0]) {
			t.Fatalf("expected existing replay sentinel preserved for scope (%q, %q), got ok=%v items=%q want=%q", replayScope.modelName, replayScope.sessionKey, ok, items, seededItems)
		}
	})

	zeroOutputCases := []struct {
		name               string
		preserveEarlyUsage bool
		inBand             bool
		leg1SSE            string
	}{
		{
			name:    "empty_shell_http400_budget_exhausted",
			leg1SSE: "data: " + `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":""}]}}],"usageMetadata":{"promptTokenCount":120,"totalTokenCount":120}}}` + "\n\n" + "data: " + `{"response":{"candidates":[{"finishReason":"CONTINUATION","continuationToken":"tok-zero-1"}]}}` + "\n\n",
		},
		{
			name:    "empty_shell_inband_budget_exhausted",
			inBand:  true,
			leg1SSE: "data: " + `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":""}]}}],"usageMetadata":{"promptTokenCount":120,"totalTokenCount":120}}}` + "\n\n" + "data: " + `{"response":{"candidates":[{"finishReason":"CONTINUATION","continuationToken":"tok-zero-2"}]}}` + "\n\n",
		},
		{
			name:    "continuation_only_http400_budget_exhausted",
			leg1SSE: "data: " + `{"response":{"candidates":[{"finishReason":"CONTINUATION","continuationToken":"tok-zero-3"}]}}` + "\n\n",
		},
		{
			name:               "early_usage_empty_shell_http400_budget_exhausted",
			preserveEarlyUsage: true,
			leg1SSE:            "data: " + `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":""}]}}],"usageMetadata":{"promptTokenCount":120,"totalTokenCount":120}}}` + "\n\n" + "data: " + `{"response":{"candidates":[{"finishReason":"CONTINUATION","continuationToken":"tok-zero-4"}]}}` + "\n\n",
		},
	}

	for _, tc := range zeroOutputCases {
		t.Run(tc.name, func(t *testing.T) {
			internalcache.ClearAntigravityReasoningReplayCache()
			t.Cleanup(internalcache.ClearAntigravityReasoningReplayCache)
			_ = installFakeTPUSleeper(t, nil)

			var reqCount atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.ReadAll(r.Body)
				if reqCount.Add(1) == 1 {
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, tc.leg1SSE)
					return
				}
				if tc.inBand {
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, "data: "+budgetExhaustedBody+"\n\n")
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, budgetExhaustedBody)
			}))
			defer server.Close()

			auth := &cliproxyauth.Auth{
				ID:       "ag-8865-" + tc.name,
				Provider: "antigravity",
				Metadata: map[string]any{
					"access_token": "token-8865",
					"expired":      time.Now().Add(24 * time.Hour).Format(time.RFC3339),
					"project_id":   "project-8865",
				},
				Attributes: map[string]string{"base_url": server.URL},
			}
			capture := &malformedFunctionCallUsageCapture{authID: auth.ID, records: make(chan usage.Record, 1)}
			usage.RegisterNamedPlugin(t.Name(), capture)
			t.Cleanup(func() {
				usage.RegisterNamedPlugin(t.Name(), malformedFunctionCallUsageNoop{})
			})

			cfg := &config.Config{
				Antigravity: config.AntigravityConfig{
					PreserveStreamUsageMetadata: tc.preserveEarlyUsage,
				},
			}
			exec := NewAntigravityExecutor(cfg)
			res, errStream := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
				Model:    "gemini-4-hydrogen",
				Payload:  issue7513RequestPayload(sdktranslator.FormatOpenAI, "gemini-4-hydrogen", true),
				Metadata: map[string]any{"session_id": "sess-8865-" + tc.name},
			}, cliproxyexecutor.Options{
				SourceFormat:   sdktranslator.FormatOpenAI,
				ResponseFormat: sdktranslator.FormatOpenAI,
				Stream:         true,
			})
			if errStream != nil {
				t.Fatalf("ExecuteStream() error = %v", errStream)
			}

			var emitted [][]byte
			var gotErr error
			for chunk := range res.Chunks {
				if chunk.Err != nil {
					gotErr = chunk.Err
					continue
				}
				if len(bytes.TrimSpace(chunk.Payload)) > 0 {
					emitted = append(emitted, bytes.Clone(chunk.Payload))
				}
			}
			if !tc.preserveEarlyUsage && len(emitted) != 0 {
				t.Fatalf("emitted %d payload chunk(s) on zero-output continuation budget exhaustion, want 0: %q", len(emitted), emitted)
			}
			for _, p := range emitted {
				if bytes.Contains(p, []byte(`"finish_reason":"length"`)) || bytes.Contains(p, []byte("MAX_TOKENS")) {
					t.Fatalf("unexpected synthetic MAX_TOKENS chunk emitted: %s", p)
				}
			}
			var sErr statusErr
			if !errors.As(gotErr, &sErr) || sErr.StatusCode() != http.StatusBadGateway {
				t.Fatalf("stream error = %#v, want 502 statusErr", gotErr)
			}

			var rec usage.Record
			select {
			case rec = <-capture.records:
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for usage record")
			}
			if !rec.Failed {
				t.Fatalf("usage record Failed = false, want true; rec=%+v", rec)
			}
		})
	}

	t.Run("control_visible_text_leg1_then_leg2_budget_exhausted_synthesizes_max_tokens", func(t *testing.T) {
		_ = installFakeTPUSleeper(t, nil)

		var reqCount atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			if reqCount.Add(1) == 1 {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, "data: "+
					`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"partial answer"}]},"finishReason":"CONTINUATION","continuationToken":"tok-ctrl-1"}],"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":12,"totalTokenCount":112}}}`+"\n\n")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, budgetExhaustedBody)
		}))
		defer server.Close()

		auth := &cliproxyauth.Auth{
			ID:       "ag-8865-ctrl-visible",
			Provider: "antigravity",
			Metadata: map[string]any{
				"access_token": "token-8865",
				"expired":      time.Now().Add(24 * time.Hour).Format(time.RFC3339),
				"project_id":   "project-8865",
			},
			Attributes: map[string]string{"base_url": server.URL},
		}
		capture := &malformedFunctionCallUsageCapture{authID: auth.ID, records: make(chan usage.Record, 1)}
		usage.RegisterNamedPlugin(t.Name(), capture)
		t.Cleanup(func() {
			usage.RegisterNamedPlugin(t.Name(), malformedFunctionCallUsageNoop{})
		})

		exec := NewAntigravityExecutor(&config.Config{})
		res, errStream := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "gemini-4-hydrogen",
			Payload: issue7513RequestPayload(sdktranslator.FormatOpenAI, "gemini-4-hydrogen", true),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatOpenAI,
			ResponseFormat: sdktranslator.FormatOpenAI,
			Stream:         true,
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}

		var gotLength bool
		for chunk := range res.Chunks {
			if chunk.Err != nil {
				t.Fatalf("control stream failed unexpectedly: %v", chunk.Err)
			}
			if bytes.Contains(chunk.Payload, []byte(`"finish_reason":"length"`)) {
				gotLength = true
			}
		}
		if !gotLength {
			t.Fatal("expected synthetic finish_reason=length for control visible-output continuation")
		}
		var rec usage.Record
		select {
		case rec = <-capture.records:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for usage record")
		}
		if rec.Failed {
			t.Fatalf("control usage record Failed = true, want false; rec=%+v", rec)
		}
	})

	t.Run("claude_post_thought_leg2_abnormal_finish_then_inband_budget_exhausted_emits_error_then_fails_502", func(t *testing.T) {
		_ = installFakeTPUSleeper(t, nil)

		var reqCount atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if reqCount.Add(1) == 1 {
				_, _ = io.WriteString(w, "data: "+
					`{"response":{"candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"thinking step"}]},"finishReason":"CONTINUATION","continuationToken":"tok-claude-abn"}]}}`+"\n\n")
				return
			}
			_, _ = io.WriteString(w, "data: "+
				`{"response":{"candidates":[{"content":{"role":"model","parts":[]},"finishReason":"MALFORMED_FUNCTION_CALL"}]}}`+"\n\n")
			_, _ = io.WriteString(w, "data: "+budgetExhaustedBody+"\n\n")
		}))
		defer server.Close()

		auth := &cliproxyauth.Auth{
			ID:       "ag-8865-claude-abn-leg2",
			Provider: "antigravity",
			Metadata: map[string]any{
				"access_token": "token-8865",
				"expired":      time.Now().Add(24 * time.Hour).Format(time.RFC3339),
				"project_id":   "project-8865",
			},
			Attributes: map[string]string{"base_url": server.URL},
		}
		capture := &malformedFunctionCallUsageCapture{authID: auth.ID, records: make(chan usage.Record, 1)}
		usage.RegisterNamedPlugin(t.Name(), capture)
		t.Cleanup(func() {
			usage.RegisterNamedPlugin(t.Name(), malformedFunctionCallUsageNoop{})
		})

		exec := NewAntigravityExecutor(&config.Config{})
		res, errStream := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "gemini-4-hydrogen",
			Payload: issue7513RequestPayload(sdktranslator.FormatClaude, "gemini-4-hydrogen", true),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatClaude,
			ResponseFormat: sdktranslator.FormatClaude,
			Stream:         true,
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}

		var sawErrorEvent bool
		var gotErr error
		for chunk := range res.Chunks {
			if chunk.Err != nil {
				gotErr = chunk.Err
				continue
			}
			if bytes.Contains(chunk.Payload, []byte("event: error")) && bytes.Contains(chunk.Payload, []byte("MALFORMED_FUNCTION_CALL")) {
				sawErrorEvent = true
			}
			if bytes.Contains(chunk.Payload, []byte("max_tokens")) {
				t.Fatalf("unexpected synthetic max_tokens event emitted on abnormal finish: %s", chunk.Payload)
			}
		}
		if !sawErrorEvent {
			t.Fatal("expected post-thought Claude SSE error event before 502 failure")
		}
		var sErr statusErr
		if !errors.As(gotErr, &sErr) || sErr.StatusCode() != http.StatusBadGateway {
			t.Fatalf("stream error = %#v, want 502 statusErr", gotErr)
		}
		var rec usage.Record
		select {
		case rec = <-capture.records:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for usage record")
		}
		if !rec.Failed {
			t.Fatalf("usage record Failed = false, want true; rec=%+v", rec)
		}
	})

	t.Run("thirty_two_legs_zero_output_exhaustion_fails_502", func(t *testing.T) {
		_ = installFakeTPUSleeper(t, nil)

		var reqCount atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			n := reqCount.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, fmt.Sprintf(`data: {"response":{"candidates":[{"finishReason":"CONTINUATION","continuationToken":"tok-zero-leg-%d"}]}}`+"\n\n", n))
		}))
		defer server.Close()

		auth := &cliproxyauth.Auth{
			ID:       "ag-8865-32legs-zero",
			Provider: "antigravity",
			Metadata: map[string]any{
				"access_token": "token-8865",
				"expired":      time.Now().Add(24 * time.Hour).Format(time.RFC3339),
				"project_id":   "project-8865",
			},
			Attributes: map[string]string{"base_url": server.URL},
		}
		capture := &malformedFunctionCallUsageCapture{authID: auth.ID, records: make(chan usage.Record, 1)}
		usage.RegisterNamedPlugin(t.Name(), capture)
		t.Cleanup(func() {
			usage.RegisterNamedPlugin(t.Name(), malformedFunctionCallUsageNoop{})
		})

		exec := NewAntigravityExecutor(&config.Config{})
		res, errStream := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "gemini-4-hydrogen",
			Payload: issue7513RequestPayload(sdktranslator.FormatOpenAI, "gemini-4-hydrogen", true),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatOpenAI,
			ResponseFormat: sdktranslator.FormatOpenAI,
			Stream:         true,
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}

		var emitted [][]byte
		var gotErr error
		for chunk := range res.Chunks {
			if chunk.Err != nil {
				gotErr = chunk.Err
				continue
			}
			if len(bytes.TrimSpace(chunk.Payload)) > 0 {
				emitted = append(emitted, bytes.Clone(chunk.Payload))
			}
		}
		if len(emitted) != 0 {
			t.Fatalf("emitted %d payload chunk(s) on 32-leg zero-output exhaustion, want 0: %q", len(emitted), emitted)
		}
		var sErr statusErr
		if !errors.As(gotErr, &sErr) || sErr.StatusCode() != http.StatusBadGateway {
			t.Fatalf("stream error = %#v, want 502 statusErr", gotErr)
		}
		var rec usage.Record
		select {
		case rec = <-capture.records:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for usage record")
		}
		if !rec.Failed {
			t.Fatalf("usage record Failed = false, want true; rec=%+v", rec)
		}
	})

	t.Run("keepalive_zero_output_continuation_budget_exhausted_fails_502", func(t *testing.T) {
		_ = installFakeTPUSleeper(t, nil)

		var reqCount atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			if reqCount.Add(1) == 1 {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, "data: "+
					`{"response":{"candidates":[{"finishReason":"CONTINUATION","continuationToken":"tok-keepalive-zero"}]}}`+"\n\n")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, budgetExhaustedBody)
		}))
		defer server.Close()

		auth := &cliproxyauth.Auth{
			ID:       "ag-8865-keepalive-zero",
			Provider: "antigravity",
			Metadata: map[string]any{
				"access_token": "token-8865",
				"expired":      time.Now().Add(24 * time.Hour).Format(time.RFC3339),
				"project_id":   "project-8865",
			},
			Attributes: map[string]string{"base_url": server.URL},
		}
		capture := &malformedFunctionCallUsageCapture{authID: auth.ID, records: make(chan usage.Record, 1)}
		usage.RegisterNamedPlugin(t.Name(), capture)
		t.Cleanup(func() {
			usage.RegisterNamedPlugin(t.Name(), malformedFunctionCallUsageNoop{})
		})

		keepalivePayload := []byte(`{"model":"gemini-4-hydrogen","stream":true,"labels":{"prompt_cache_keep_alive":"true"},"messages":[{"role":"user","content":"ping"}]}`)
		if !isAntigravityPromptCacheKeepalivePayload(keepalivePayload) {
			t.Fatal("expected test payload to be recognized as prompt-cache keepalive")
		}

		exec := NewAntigravityExecutor(&config.Config{})
		res, errStream := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "gemini-4-hydrogen",
			Payload: keepalivePayload,
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatOpenAI,
			ResponseFormat: sdktranslator.FormatOpenAI,
			Stream:         true,
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}

		var emitted [][]byte
		var gotErr error
		for chunk := range res.Chunks {
			if chunk.Err != nil {
				gotErr = chunk.Err
				continue
			}
			if len(bytes.TrimSpace(chunk.Payload)) > 0 {
				emitted = append(emitted, bytes.Clone(chunk.Payload))
			}
		}
		if len(emitted) != 0 {
			t.Fatalf("emitted %d payload chunk(s) on zero-output keepalive continuation budget exhaustion, want 0: %q", len(emitted), emitted)
		}
		var sErr statusErr
		if !errors.As(gotErr, &sErr) || sErr.StatusCode() != http.StatusBadGateway {
			t.Fatalf("stream error = %#v, want 502 statusErr", gotErr)
		}
		var rec usage.Record
		select {
		case rec = <-capture.records:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for usage record")
		}
		if !rec.Failed {
			t.Fatalf("usage record Failed = false, want true; rec=%+v", rec)
		}
	})
}

func TestIssue8865_CompactionValidationPreservesCreditsFailureAndPublishesFailureUsage(t *testing.T) {
	models := []struct {
		name      string
		model     string
		sseStream bool
	}{
		{name: "gemini_execute", model: "gemini-3.7-flash", sseStream: false},
		{name: "claude_nonstream", model: "claude-sonnet-4-6", sseStream: true},
	}

	invalidResponses := []struct {
		name        string
		body        string
		wantReqStop bool
	}{
		{
			name:        "tool_call_item",
			body:        `{"response":{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"lookup","args":{"q":"x"}}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":15,"totalTokenCount":115}}}`,
			wantReqStop: true,
		},
		{
			name: "incomplete_max_tokens",
			body: `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"Truncated summary"}]},"finishReason":"MAX_TOKENS"}],"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":20,"totalTokenCount":120}}}`,
		},
		{
			name: "empty_summary_text_thought_only",
			body: `{"response":{"candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"internal notes only"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":100,"thoughtsTokenCount":12,"totalTokenCount":112}}}`,
		},
	}

	for _, m := range models {
		for _, inv := range invalidResponses {
			for _, stream := range []bool{false, true} {
				tcName := fmt.Sprintf("%s/%s/stream=%t", m.name, inv.name, stream)
				t.Run(tcName, func(t *testing.T) {
					resetAntigravityCreditsRetryState()
					t.Cleanup(resetAntigravityCreditsRetryState)

					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						_, _ = io.ReadAll(r.Body)
						if m.sseStream {
							w.Header().Set("Content-Type", "text/event-stream")
							w.WriteHeader(http.StatusOK)
							_, _ = io.WriteString(w, "data: "+inv.body+"\n\n")
							return
						}
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusOK)
						_, _ = io.WriteString(w, inv.body)
					}))
					defer server.Close()

					cfg := newIssue7882PooledConfig("6h", true)
					exec := NewAntigravityExecutor(cfg)
					auth := newIssue7882Auth("ag-8865-cmp-"+tcName, server.URL)
					t.Cleanup(func() {
						closeAntigravityAuthIdleTransports(auth)
						cliproxyauth.SetAntigravityCreditsHintForAuth(auth, cliproxyauth.AntigravityCreditsHint{})
					})

					markAntigravityCreditsPermanentlyDisabled(auth)

					usageCap := &malformedFunctionCallUsageCapture{authID: auth.ID, records: make(chan usage.Record, 2)}
					usage.RegisterNamedPlugin(t.Name(), usageCap)
					t.Cleanup(func() {
						usage.RegisterNamedPlugin(t.Name(), malformedFunctionCallUsageNoop{})
					})

					apiCap := logging.NewDeferredAPICapture()
					ctx := logging.WithDeferredAPICapture(cliproxyauth.WithAntigravityCredits(context.Background()), apiCap)

					var errExec error
					if stream {
						payload := []byte(fmt.Sprintf(`{"model":%q,"stream":true,"input":[{"type":"message","role":"user","content":"context"},{"type":"compaction_trigger"}]}`, m.model))
						var res *cliproxyexecutor.StreamResult
						res, errExec = exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{
							Model:   m.model,
							Payload: payload,
						}, cliproxyexecutor.Options{
							SourceFormat:   sdktranslator.FormatOpenAIResponse,
							ResponseFormat: sdktranslator.FormatOpenAIResponse,
							Stream:         true,
						})
						if errExec == nil && res != nil {
							for chunk := range res.Chunks {
								if chunk.Err != nil {
									errExec = chunk.Err
								}
							}
						}
					} else {
						payload := []byte(fmt.Sprintf(`{"model":%q,"input":[{"type":"message","role":"user","content":"context"}]}`, m.model))
						_, errExec = exec.Execute(ctx, auth, cliproxyexecutor.Request{
							Model:   m.model,
							Payload: payload,
						}, cliproxyexecutor.Options{
							SourceFormat:   sdktranslator.FormatOpenAIResponse,
							ResponseFormat: sdktranslator.FormatOpenAIResponse,
							Alt:            "responses/compact",
						})
					}

					var sErr statusErr
					if !errors.As(errExec, &sErr) || sErr.StatusCode() != http.StatusBadGateway {
						t.Fatalf("compaction error = %#v, want 502 statusErr", errExec)
					}
					if inv.wantReqStop && !sErr.requestStop {
						t.Fatalf("expected requestStop=true for non-summary output item, got %+v", sErr)
					}
					if _, loaded := antigravityCreditsFailureByAuth.Load(antigravityCreditsTestCacheKey(auth)); !loaded {
						t.Fatal("invalid compaction summary prematurely cleared antigravityCreditsFailureByAuth")
					}
					var rec usage.Record
					select {
					case rec = <-usageCap.records:
					case <-time.After(3 * time.Second):
						t.Fatal("timed out waiting for usage record")
					}
					if !rec.Failed {
						t.Fatalf("usage record Failed = false, want true; rec=%+v", rec)
					}
					if rec.Detail.InputTokens != 100 {
						t.Fatalf("usage record InputTokens = %d, want 100", rec.Detail.InputTokens)
					}
					if diags := apiCap.ResponseDiagnostics(); len(diags) == 0 {
						t.Fatal("expected helps.RecordAPIResponseError to record compaction 502 diagnostic")
					}
				})
			}
		}

		t.Run(m.name+"/valid_summary_clears_credits_failure_and_publishes_success", func(t *testing.T) {
			resetAntigravityCreditsRetryState()
			t.Cleanup(resetAntigravityCreditsRetryState)

			validBody := `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"Valid summary"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":80,"candidatesTokenCount":10,"totalTokenCount":90}}}`
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.ReadAll(r.Body)
				if m.sseStream {
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, "data: "+validBody+"\n\n")
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, validBody)
			}))
			defer server.Close()

			cfg := newIssue7882PooledConfig("6h", true)
			exec := NewAntigravityExecutor(cfg)
			auth := newIssue7882Auth("ag-8865-cmp-ok-"+m.name, server.URL)
			t.Cleanup(func() {
				closeAntigravityAuthIdleTransports(auth)
				cliproxyauth.SetAntigravityCreditsHintForAuth(auth, cliproxyauth.AntigravityCreditsHint{})
			})

			markAntigravityCreditsPermanentlyDisabled(auth)

			usageCap := &malformedFunctionCallUsageCapture{authID: auth.ID, records: make(chan usage.Record, 2)}
			usage.RegisterNamedPlugin(t.Name(), usageCap)
			t.Cleanup(func() {
				usage.RegisterNamedPlugin(t.Name(), malformedFunctionCallUsageNoop{})
			})

			ctx := cliproxyauth.WithAntigravityCredits(context.Background())
			payload := []byte(fmt.Sprintf(`{"model":%q,"input":[{"type":"message","role":"user","content":"context"}]}`, m.model))
			resp, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
				Model:   m.model,
				Payload: payload,
			}, cliproxyexecutor.Options{
				SourceFormat:   sdktranslator.FormatOpenAIResponse,
				ResponseFormat: sdktranslator.FormatOpenAIResponse,
				Alt:            "responses/compact",
			})
			if errExec != nil {
				t.Fatalf("valid compaction Execute() error = %v", errExec)
			}
			if got := ojson.GetBytesNoCopy(resp.Payload, "output.0.type").String(); got != "compaction" {
				t.Fatalf("output.0.type = %q, want compaction; payload=%s", got, resp.Payload)
			}
			if _, loaded := antigravityCreditsFailureByAuth.Load(antigravityCreditsTestCacheKey(auth)); loaded {
				t.Fatal("valid compaction summary should clear antigravityCreditsFailureByAuth")
			}
			var rec usage.Record
			select {
			case rec = <-usageCap.records:
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for usage record")
			}
			if rec.Failed {
				t.Fatalf("valid compaction usage record Failed = true, want false; rec=%+v", rec)
			}
		})
	}
}
