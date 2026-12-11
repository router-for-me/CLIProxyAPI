package executor

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestAntigravityConvertStreamChunksToNonStreamIssue8864_PreservesTerminalFinishReason(t *testing.T) {
	exec := &AntigravityExecutor{}

	t.Run("trailing FINISH_REASON_UNSPECIFIED does not overwrite MAX_TOKENS", func(t *testing.T) {
		chunks := [][]byte{
			[]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"partial answer"}]},"finishReason":"MAX_TOKENS"}],"modelVersion":"gemini-3-pro","responseId":"resp-8864-1"}}`),
			[]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[]},"finishReason":"FINISH_REASON_UNSPECIFIED"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}}`),
		}
		out := exec.convertStreamChunksToNonStream(chunks)
		if got := ojson.GetBytes(out, "response.candidates.0.finishReason").String(); got != "MAX_TOKENS" {
			t.Fatalf("finishReason = %q, want MAX_TOKENS; out=%s", got, out)
		}
	})

	t.Run("trailing string zero does not overwrite MALFORMED_FUNCTION_CALL and preserves zero-output detection", func(t *testing.T) {
		chunks := [][]byte{
			[]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[]},"finishReason":"MALFORMED_FUNCTION_CALL"}],"modelVersion":"gemini-3-pro","responseId":"resp-8864-2"}}`),
			[]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[]},"finishReason":"0"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":0,"totalTokenCount":10}}}`),
		}
		out := exec.convertStreamChunksToNonStream(chunks)
		if got := ojson.GetBytes(out, "response.candidates.0.finishReason").String(); got != "MALFORMED_FUNCTION_CALL" {
			t.Fatalf("finishReason = %q, want MALFORMED_FUNCTION_CALL; out=%s", got, out)
		}
		fr, _, zeroOutput := helps.CheckGeminiZeroOutputNonStream(sdktranslator.FormatClaude, out, true)
		if !zeroOutput || fr != "MALFORMED_FUNCTION_CALL" {
			t.Fatalf("CheckGeminiZeroOutputNonStream() = (%q, %v), want (MALFORMED_FUNCTION_CALL, true); out=%s", fr, zeroOutput, out)
		}
	})

	t.Run("trailing numeric zero does not overwrite SAFETY", func(t *testing.T) {
		chunks := [][]byte{
			[]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"blocked"}]},"finishReason":"SAFETY"}]}}`),
			[]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[]},"finishReason":0}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":1,"totalTokenCount":11}}}`),
		}
		out := exec.convertStreamChunksToNonStream(chunks)
		if got := ojson.GetBytes(out, "response.candidates.0.finishReason").String(); got != "SAFETY" {
			t.Fatalf("finishReason = %q, want SAFETY; out=%s", got, out)
		}
	})

	t.Run("trailing snake_case FINISH_REASON_UNSPECIFIED does not overwrite STOP", func(t *testing.T) {
		chunks := [][]byte{
			[]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"done"}]},"finishReason":"STOP"}]}}`),
			[]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[]},"finish_reason":"FINISH_REASON_UNSPECIFIED"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":2,"totalTokenCount":12}}}`),
		}
		out := exec.convertStreamChunksToNonStream(chunks)
		if got := ojson.GetBytes(out, "response.candidates.0.finishReason").String(); got != "STOP" {
			t.Fatalf("finishReason = %q, want STOP; out=%s", got, out)
		}
		if ojson.GetBytes(out, "response.candidates.0.finish_reason").Exists() {
			t.Fatalf("unexpected snake_case finish_reason in output: %s", out)
		}
	})

	t.Run("trailing CONTINUATION does not overwrite prior terminal finishReason", func(t *testing.T) {
		chunks := [][]byte{
			[]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"done"}]},"finishReason":"STOP"}]}}`),
			[]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[]},"finishReason":"CONTINUATION"}]}}`),
		}
		out := exec.convertStreamChunksToNonStream(chunks)
		if got := ojson.GetBytes(out, "response.candidates.0.finishReason").String(); got != "STOP" {
			t.Fatalf("finishReason = %q, want STOP; out=%s", got, out)
		}
	})

	t.Run("same-chunk placeholder alias does not overwrite terminal finishReason", func(t *testing.T) {
		chunks := [][]byte{
			[]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"done"}]},"finishReason":"MAX_TOKENS","finish_reason":"FINISH_REASON_UNSPECIFIED"}]}}`),
		}
		out := exec.convertStreamChunksToNonStream(chunks)
		if got := ojson.GetBytes(out, "response.candidates.0.finishReason").String(); got != "MAX_TOKENS" {
			t.Fatalf("finishReason = %q, want MAX_TOKENS; out=%s", got, out)
		}
	})

	t.Run("placeholder-only stream clears residual finishReason from template", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			reason string
		}{
			{name: "unspecified", reason: `"FINISH_REASON_UNSPECIFIED"`},
			{name: "string_zero", reason: `"0"`},
			{name: "numeric_zero", reason: `0`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				chunks := [][]byte{
					[]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"hello"}]},"finishReason":` + tc.reason + `}]}}`),
				}
				out := exec.convertStreamChunksToNonStream(chunks)
				if fr := ojson.GetBytes(out, "response.candidates.0.finishReason"); fr.Exists() {
					t.Fatalf("expected placeholder finishReason to be cleared, got %s; out=%s", fr.Raw, out)
				}
			})
		}
	})

	t.Run("control preserves CONTINUATION when no prior terminal finishReason exists", func(t *testing.T) {
		chunks := [][]byte{
			[]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"part 1"}]}}]}}`),
			[]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[]},"finishReason":"CONTINUATION","continuationToken":"tok-8864"}]}}`),
		}
		out := exec.convertStreamChunksToNonStream(chunks)
		if got := ojson.GetBytes(out, "response.candidates.0.finishReason").String(); got != "CONTINUATION" {
			t.Fatalf("finishReason = %q, want CONTINUATION; out=%s", got, out)
		}
		if got := ojson.GetBytes(out, "response.candidates.0.continuationToken").String(); got != "tok-8864" {
			t.Fatalf("continuationToken = %q, want tok-8864; out=%s", got, out)
		}
	})
}

func TestAntigravityConvertStreamChunksToNonStreamIssue8864_PreservesRoleOnEmptyOrNullTrailingChunk(t *testing.T) {
	exec := &AntigravityExecutor{}

	for _, tc := range []struct {
		name     string
		roleJSON string
	}{
		{name: "empty_string", roleJSON: `""`},
		{name: "null_value", roleJSON: `null`},
		{name: "whitespace_only", roleJSON: `"   "`},
		{name: "non_string_number", roleJSON: `123`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chunks := [][]byte{
				[]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"hello"}]}}]}}`),
				[]byte(`{"response":{"candidates":[{"content":{"role":` + tc.roleJSON + `,"parts":[]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":2,"totalTokenCount":7}}}`),
			}
			out := exec.convertStreamChunksToNonStream(chunks)
			roleRes := ojson.GetBytes(out, "response.candidates.0.content.role")
			if roleRes.Type != ojson.String || roleRes.String() != "model" {
				t.Fatalf("candidates.0.content.role = (%v, %q), want (String, %q); out=%s", roleRes.Type, roleRes.String(), "model", out)
			}
		})
	}
}

func TestAntigravityExecuteClaudeNonStreamIssue8864_EndToEnd(t *testing.T) {
	const model = "gemini-3-pro"

	t.Run("Claude non-stream preserves max_tokens when trailing usage chunk carries FINISH_REASON_UNSPECIFIED", func(t *testing.T) {
		sseStream := `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"cut short"}]},"finishReason":"MAX_TOKENS"}],"modelVersion":"` + model + `","responseId":"resp-e2e-claude"}}` + "\n\n" +
			`data: {"response":{"candidates":[{"content":{"role":"","parts":[]},"finishReason":"FINISH_REASON_UNSPECIFIED"}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":5,"totalTokenCount":17}}}` + "\n\n"

		exec := NewAntigravityExecutor(&config.Config{})
		auth := newIssue7881TestAuth("auth-issue8864-claude")
		reqCtx := context.WithValue(context.Background(), "cliproxy.roundtripper", roundTripperFunc(func(_ *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(sseStream)),
			}, nil
		}))

		resp, errExec := exec.Execute(reqCtx, auth, cliproxyexecutor.Request{
			Model:   model,
			Payload: []byte(`{"model":"` + model + `","max_tokens":64,"stream":false,"messages":[{"role":"user","content":"hi"}]}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatClaude,
			ResponseFormat: sdktranslator.FormatClaude,
			Stream:         false,
		})
		if errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}
		if got := ojson.GetBytes(resp.Payload, "stop_reason").String(); got != "max_tokens" {
			t.Fatalf("stop_reason = %q, want max_tokens; payload=%s", got, resp.Payload)
		}
	})

	t.Run("OpenAI non-stream preserves length when trailing usage chunk carries FINISH_REASON_UNSPECIFIED", func(t *testing.T) {
		sseStream := `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"cut short"}]},"finishReason":"MAX_TOKENS"}],"modelVersion":"` + model + `","responseId":"resp-e2e-openai"}}` + "\n\n" +
			`data: {"response":{"candidates":[{"content":{"role":null,"parts":[]},"finishReason":"FINISH_REASON_UNSPECIFIED"}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":5,"totalTokenCount":17}}}` + "\n\n"

		exec := NewAntigravityExecutor(&config.Config{})
		auth := newIssue7881TestAuth("auth-issue8864-openai")
		reqCtx := context.WithValue(context.Background(), "cliproxy.roundtripper", roundTripperFunc(func(_ *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(sseStream)),
			}, nil
		}))

		resp, errExec := exec.Execute(reqCtx, auth, cliproxyexecutor.Request{
			Model:   model,
			Payload: []byte(`{"model":"` + model + `","stream":false,"messages":[{"role":"user","content":"hi"}]}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatOpenAI,
			ResponseFormat: sdktranslator.FormatOpenAI,
			Stream:         false,
		})
		if errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}
		if got := ojson.GetBytes(resp.Payload, "choices.0.finish_reason").String(); got != "length" {
			t.Fatalf("choices.0.finish_reason = %q, want length; payload=%s", got, resp.Payload)
		}
	})

	t.Run("Zero-output MALFORMED_FUNCTION_CALL is still rejected when followed by trailing FINISH_REASON_UNSPECIFIED", func(t *testing.T) {
		sseStream := `data: {"response":{"candidates":[{"content":{"role":"model","parts":[]},"finishReason":"MALFORMED_FUNCTION_CALL"}],"modelVersion":"` + model + `","responseId":"resp-e2e-malformed"}}` + "\n\n" +
			`data: {"response":{"candidates":[{"content":{"role":"","parts":[]},"finishReason":"FINISH_REASON_UNSPECIFIED"}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":0,"totalTokenCount":12}}}` + "\n\n"

		exec := NewAntigravityExecutor(&config.Config{})
		auth := newIssue7881TestAuth("auth-issue8864-malformed")
		reqCtx := context.WithValue(context.Background(), "cliproxy.roundtripper", roundTripperFunc(func(_ *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(sseStream)),
			}, nil
		}))

		_, errExec := exec.Execute(reqCtx, auth, cliproxyexecutor.Request{
			Model:   model,
			Payload: []byte(`{"model":"` + model + `","max_tokens":64,"stream":false,"messages":[{"role":"user","content":"hi"}]}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatClaude,
			ResponseFormat: sdktranslator.FormatClaude,
			Stream:         false,
		})
		if errExec == nil {
			t.Fatalf("expected error for zero-output MALFORMED_FUNCTION_CALL, got nil")
		}
		if !strings.Contains(errExec.Error(), "MALFORMED_FUNCTION_CALL") {
			t.Fatalf("expected error mentioning MALFORMED_FUNCTION_CALL, got: %v", errExec)
		}
	})

	t.Run("Gemini non-stream preserves model role and STOP when trailing chunk has empty role and FINISH_REASON_UNSPECIFIED", func(t *testing.T) {
		sseStream := `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"hello"}]},"finishReason":"STOP"}],"modelVersion":"` + model + `","responseId":"resp-e2e-gemini"}}` + "\n\n" +
			`data: {"response":{"candidates":[{"content":{"role":"","parts":[]},"finishReason":"FINISH_REASON_UNSPECIFIED"}],"usageMetadata":{"promptTokenCount":8,"candidatesTokenCount":3,"totalTokenCount":11}}}` + "\n\n"

		exec := NewAntigravityExecutor(&config.Config{})
		auth := newIssue7881TestAuth("auth-issue8864-gemini")
		reqCtx := context.WithValue(context.Background(), "cliproxy.roundtripper", roundTripperFunc(func(_ *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(sseStream)),
			}, nil
		}))

		resp, errExec := exec.Execute(reqCtx, auth, cliproxyexecutor.Request{
			Model:   model,
			Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatGemini,
			ResponseFormat: sdktranslator.FormatGemini,
			Stream:         false,
		})
		if errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}
		if got := ojson.GetBytes(resp.Payload, "candidates.0.content.role").String(); got != "model" {
			t.Fatalf("candidates.0.content.role = %q, want model; payload=%s", got, resp.Payload)
		}
		if got := ojson.GetBytes(resp.Payload, "candidates.0.finishReason").String(); got != "STOP" {
			t.Fatalf("candidates.0.finishReason = %q, want STOP; payload=%s", got, resp.Payload)
		}
	})

	t.Run("Execute ignores trailing CONTINUATION without token after prior terminal STOP", func(t *testing.T) {
		sseStream := `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"all done"}]},"finishReason":"STOP"}],"modelVersion":"` + model + `","responseId":"resp-e2e-cont-notok"}}` + "\n\n" +
			`data: {"response":{"candidates":[{"content":{"role":"","parts":[]},"finishReason":"CONTINUATION"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":4,"totalTokenCount":14}}}` + "\n\n"

		exec := NewAntigravityExecutor(&config.Config{})
		auth := newIssue7881TestAuth("auth-issue8864-cont-notok")
		var upstreamCalls int
		reqCtx := context.WithValue(context.Background(), "cliproxy.roundtripper", roundTripperFunc(func(_ *http.Request) (*http.Response, error) {
			upstreamCalls++
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(sseStream)),
			}, nil
		}))

		resp, errExec := exec.Execute(reqCtx, auth, cliproxyexecutor.Request{
			Model:   model,
			Payload: []byte(`{"model":"` + model + `","max_tokens":64,"stream":false,"messages":[{"role":"user","content":"hi"}]}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatClaude,
			ResponseFormat: sdktranslator.FormatClaude,
			Stream:         false,
		})
		if errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}
		if upstreamCalls != 1 {
			t.Fatalf("upstreamCalls = %d, want 1", upstreamCalls)
		}
		if got := ojson.GetBytes(resp.Payload, "stop_reason").String(); got != "end_turn" {
			t.Fatalf("stop_reason = %q, want end_turn; payload=%s", got, resp.Payload)
		}
	})

	t.Run("Execute ignores trailing CONTINUATION with token after prior terminal MAX_TOKENS without extra upstream request", func(t *testing.T) {
		sseStream := `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"cut short"}]},"finishReason":"MAX_TOKENS"}],"modelVersion":"` + model + `","responseId":"resp-e2e-cont-tok"}}` + "\n\n" +
			`data: {"response":{"candidates":[{"content":{"role":"","parts":[]},"finishReason":"CONTINUATION","continuationToken":"tok-stale-trailing"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}}` + "\n\n"

		exec := NewAntigravityExecutor(&config.Config{})
		auth := newIssue7881TestAuth("auth-issue8864-cont-tok")
		var upstreamCalls int
		reqCtx := context.WithValue(context.Background(), "cliproxy.roundtripper", roundTripperFunc(func(_ *http.Request) (*http.Response, error) {
			upstreamCalls++
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(sseStream)),
			}, nil
		}))

		resp, errExec := exec.Execute(reqCtx, auth, cliproxyexecutor.Request{
			Model:   model,
			Payload: []byte(`{"model":"` + model + `","max_tokens":64,"stream":false,"messages":[{"role":"user","content":"hi"}]}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatClaude,
			ResponseFormat: sdktranslator.FormatClaude,
			Stream:         false,
		})
		if errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}
		if upstreamCalls != 1 {
			t.Fatalf("upstreamCalls = %d, want 1", upstreamCalls)
		}
		if got := ojson.GetBytes(resp.Payload, "stop_reason").String(); got != "max_tokens" {
			t.Fatalf("stop_reason = %q, want max_tokens; payload=%s", got, resp.Payload)
		}
	})

	t.Run("Gemini Execute drops stale trailing continuationToken after prior terminal STOP", func(t *testing.T) {
		sseStream := `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"finished"}]},"finishReason":"STOP"}],"modelVersion":"` + model + `","responseId":"resp-e2e-gemini-cont-tok"}}` + "\n\n" +
			`data: {"response":{"candidates":[{"content":{"role":"","parts":[]},"finishReason":"CONTINUATION","continuationToken":"tok-stale-gemini"}],"usageMetadata":{"promptTokenCount":8,"candidatesTokenCount":3,"totalTokenCount":11}}}` + "\n\n"

		exec := NewAntigravityExecutor(&config.Config{})
		auth := newIssue7881TestAuth("auth-issue8864-gemini-cont-tok")
		var upstreamCalls int
		reqCtx := context.WithValue(context.Background(), "cliproxy.roundtripper", roundTripperFunc(func(_ *http.Request) (*http.Response, error) {
			upstreamCalls++
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(sseStream)),
			}, nil
		}))

		resp, errExec := exec.Execute(reqCtx, auth, cliproxyexecutor.Request{
			Model:   model,
			Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatGemini,
			ResponseFormat: sdktranslator.FormatGemini,
			Stream:         false,
		})
		if errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}
		if upstreamCalls != 1 {
			t.Fatalf("upstreamCalls = %d, want 1", upstreamCalls)
		}
		if got := ojson.GetBytes(resp.Payload, "candidates.0.finishReason").String(); got != "STOP" {
			t.Fatalf("candidates.0.finishReason = %q, want STOP; payload=%s", got, resp.Payload)
		}
		if got := ojson.GetBytes(resp.Payload, "candidates.0.content.role").String(); got != "model" {
			t.Fatalf("candidates.0.content.role = %q, want model; payload=%s", got, resp.Payload)
		}
		if ct := ojson.GetBytes(resp.Payload, "candidates.0.continuationToken"); ct.Exists() {
			t.Fatalf("unexpected stale continuationToken on terminal response: %s; payload=%s", ct.Raw, resp.Payload)
		}
	})

	t.Run("Control Execute still resumes normal multi-leg CONTINUATION when no prior terminal finishReason exists", func(t *testing.T) {
		leg1Stream := `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"part 1 "}]},"finishReason":"CONTINUATION","continuationToken":"tok-leg-2"}],"modelVersion":"` + model + `","responseId":"resp-e2e-cont-ok","usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":2,"totalTokenCount":12}}}` + "\n\n"
		leg2Stream := `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"part 2"}]},"finishReason":"STOP"}],"modelVersion":"` + model + `","responseId":"resp-e2e-cont-ok","usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":3,"totalTokenCount":13}}}` + "\n\n"

		exec := NewAntigravityExecutor(&config.Config{})
		auth := newIssue7881TestAuth("auth-issue8864-cont-ok")
		var upstreamCalls int
		reqCtx := context.WithValue(context.Background(), "cliproxy.roundtripper", roundTripperFunc(func(_ *http.Request) (*http.Response, error) {
			upstreamCalls++
			body := leg1Stream
			if upstreamCalls > 1 {
				body = leg2Stream
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		}))

		resp, errExec := exec.Execute(reqCtx, auth, cliproxyexecutor.Request{
			Model:   model,
			Payload: []byte(`{"model":"` + model + `","max_tokens":64,"stream":false,"messages":[{"role":"user","content":"hi"}]}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatClaude,
			ResponseFormat: sdktranslator.FormatClaude,
			Stream:         false,
		})
		if errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}
		if upstreamCalls != 2 {
			t.Fatalf("upstreamCalls = %d, want 2", upstreamCalls)
		}
		if got := ojson.GetBytes(resp.Payload, "stop_reason").String(); got != "end_turn" {
			t.Fatalf("stop_reason = %q, want end_turn; payload=%s", got, resp.Payload)
		}
		if got := ojson.GetBytes(resp.Payload, "content.0.text").String(); got != "part 1 part 2" {
			t.Fatalf("content.0.text = %q, want %q; payload=%s", got, "part 1 part 2", resp.Payload)
		}
	})
}
