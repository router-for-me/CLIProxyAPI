package executor

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	internalcache "github.com/router-for-me/CLIProxyAPI/v8/internal/cache"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

func installIssue9281DebugHook(t *testing.T) *logtest.Hook {
	t.Helper()
	logger := log.StandardLogger()
	oldLevel := logger.GetLevel()
	oldHooks := logger.ReplaceHooks(make(log.LevelHooks))
	oldOutput := logger.Out
	logger.SetLevel(log.DebugLevel)
	logger.SetOutput(io.Discard)
	hook := logtest.NewLocal(logger)
	t.Cleanup(func() {
		logger.SetLevel(oldLevel)
		logger.ReplaceHooks(oldHooks)
		logger.SetOutput(oldOutput)
	})
	return hook
}

func newIssue9281TestAuth(id string) *cliproxyauth.Auth {
	return &cliproxyauth.Auth{
		ID:       id,
		Index:    "idx-" + id,
		Provider: "antigravity",
		Metadata: map[string]any{
			"access_token": "token-9281",
			"expired":      time.Now().Add(24 * time.Hour).Format(time.RFC3339),
			"project_id":   "project-9281",
		},
	}
}

type issue9281BlockingStreamBody struct {
	ctx        context.Context
	initial    []byte
	sentInit   bool
	readingCh  chan struct{}
	signalOnce sync.Once
}

func (b *issue9281BlockingStreamBody) Read(p []byte) (int, error) {
	if !b.sentInit && len(b.initial) > 0 {
		b.sentInit = true
		n := copy(p, b.initial)
		b.initial = b.initial[n:]
		if len(b.initial) > 0 {
			b.sentInit = false
		}
		return n, nil
	}
	b.signalOnce.Do(func() {
		if b.readingCh != nil {
			close(b.readingCh)
		}
	})
	<-b.ctx.Done()
	return 0, b.ctx.Err()
}

func (b *issue9281BlockingStreamBody) Close() error {
	return nil
}

func TestIssue9281_AntigravityStreamLogsCarryRequestID(t *testing.T) {
	internalcache.ClearAntigravityReasoningReplayCache()
	t.Cleanup(internalcache.ClearAntigravityReasoningReplayCache)

	hook := installIssue9281DebugHook(t)
	const reqID = "019b9281-0000-7000-8000-111122223333"

	auth := newIssue9281TestAuth("ag-9281-reqid")
	// 1. Native Antigravity payload carrying a sibling bypass signature exercises
	//    gemini_sanitize.go and thinking/apply.go.
	// 2. OpenAI Chat Completions payload exercises thinking/apply.go and
	//    antigravity_reasoning_replay.go accumulator commit.
	nativePayload := []byte(`{
		"request": {
			"contents": [
				{"role": "user", "parts": [{"text": "hi"}]},
				{"role": "model", "parts": [
					{"functionCall": {"id": "call_1", "name": "tool_a", "args": {}}, "thoughtSignature": "skip_thought_signature_validator"},
					{"functionCall": {"id": "call_2", "name": "tool_b", "args": {}}, "thoughtSignature": "skip_thought_signature_validator"}
				]},
				{"role": "user", "parts": [
					{"functionResponse": {"id": "call_1", "name": "tool_a", "response": {"result": "ok"}}},
					{"functionResponse": {"id": "call_2", "name": "tool_b", "response": {"result": "ok"}}}
				]}
			]
		}
	}`)
	openAIPayload := []byte(`{
		"model": "gemini-4-helium(xhigh)",
		"stream": true,
		"messages": [{"role": "user", "content": "hi"}]
	}`)

	ctx := logging.WithRequestID(context.Background(), reqID)
	ctx = context.WithValue(ctx, "cliproxy.roundtripper", roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		_, _ = io.ReadAll(req.Body)
		sse := "data: " + `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"done"}]},"finishReason":"STOP"}]}}` + "\n\n"
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(sse)),
		}, nil
	}))

	exec := NewAntigravityExecutor(&config.Config{})
	for _, tc := range []struct {
		format  sdktranslator.Format
		payload []byte
	}{
		{format: sdktranslator.FormatAntigravity, payload: nativePayload},
		{format: sdktranslator.FormatOpenAI, payload: openAIPayload},
	} {
		res, errStream := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{
			Model:   "gemini-4-helium(xhigh)",
			Payload: tc.payload,
		}, cliproxyexecutor.Options{
			SourceFormat:    tc.format,
			ResponseFormat:  tc.format,
			OriginalRequest: tc.payload,
			Stream:          true,
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream(%s) error = %v", tc.format, errStream)
		}
		for chunk := range res.Chunks {
			if chunk.Err != nil {
				t.Fatalf("unexpected chunk error (%s): %v", tc.format, chunk.Err)
			}
		}
	}

	var sawSanitize, sawThinking, sawReplayCommit bool
	for _, entry := range hook.AllEntries() {
		switch {
		case strings.Contains(entry.Message, "gemini request: sanitized"):
			sawSanitize = true
			if got := entry.Data["request_id"]; got != reqID {
				t.Errorf("sanitize log missing request_id: got %v, want %q (msg=%q)", got, reqID, entry.Message)
			}
		case strings.HasPrefix(entry.Message, "thinking:"):
			sawThinking = true
			if got := entry.Data["request_id"]; got != reqID {
				t.Errorf("thinking log missing request_id: got %v, want %q (msg=%q)", got, reqID, entry.Message)
			}
		case strings.Contains(entry.Message, "antigravity replay: accumulator commit"):
			sawReplayCommit = true
			if got := entry.Data["request_id"]; got != reqID {
				t.Errorf("replay commit log missing request_id: got %v, want %q (msg=%q)", got, reqID, entry.Message)
			}
		}
	}
	if !sawSanitize {
		t.Error("expected at least one gemini_sanitize debug log")
	}
	if !sawThinking {
		t.Error("expected at least one thinking debug log")
	}
	if !sawReplayCommit {
		t.Error("expected at least one antigravity replay commit debug log")
	}
}

func TestIssue9281_ReplayLedgerAndContextHashLogsCarryRequestID(t *testing.T) {
	internalcache.ClearAntigravityReasoningReplayCache()
	t.Cleanup(internalcache.ClearAntigravityReasoningReplayCache)

	hook := installIssue9281DebugHook(t)
	const reqID = "019b9281-0000-7000-8000-444455556666"
	ctx := logging.WithRequestID(context.Background(), reqID)

	const modelName = "gemini-4-helium"
	sessionID := "sess-9281-ctx-hash"
	callID := "cpa_gemini_0123456789abcdef0123456789abcdef"

	doc := ojson.NewDocString(`{"request":{"sessionId":"` + sessionID + `","contents":[{"role":"user","parts":[{"text":"changed context"}]},{"role":"model","parts":[{"functionCall":{"id":"` + callID + `","name":"lookup","args":{"q":"a"}}}]}]}}`)
	req := cliproxyexecutor.Request{
		Model:   modelName,
		Payload: doc.Bytes(),
	}
	opts := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatClaude,
	}
	scope := antigravityReasoningReplayScopeFromRequestDoc(ctx, modelName, req, opts, doc)
	if !scope.valid() {
		t.Fatal("expected valid replay scope")
	}

	item := []byte(`{"type":"function_call_part","call_id":"` + callID + `","name":"lookup","args":{"q":"a"},"thoughtSignature":"EjQKMgEMOdbHO0Gd+c9Mxk4ELwPGbpCEcp2mFfYYLix2UVtBH3fL8GECc4+JITVnHF4qZDsA","contextHash":"deadbeef"}`)
	if _, errReplace := internalcache.ReplaceAntigravityReasoningReplayItemsIfUnchanged(ctx, scope.modelName, scope.sessionKey, internalcache.AntigravityReasoningReplaySnapshot{}, [][]byte{item}); errReplace != nil {
		t.Fatalf("seed replay cache: %v", errReplace)
	}

	_, _, errApply := applyAntigravityReasoningReplayCacheDoc(ctx, modelName, req, opts, doc)
	if errApply != nil {
		t.Fatalf("applyAntigravityReasoningReplayCacheDoc error: %v", errApply)
	}

	var sawLedger, sawContextHashReject bool
	for _, entry := range hook.AllEntries() {
		switch {
		case strings.Contains(entry.Message, "antigravity replay: ledger items="):
			sawLedger = true
			if got := entry.Data["request_id"]; got != reqID {
				t.Errorf("replay ledger log missing request_id: got %v, want %q (msg=%q)", got, reqID, entry.Message)
			}
		case strings.Contains(entry.Message, "antigravity replay: context hash rejected"):
			sawContextHashReject = true
			if got := entry.Data["request_id"]; got != reqID {
				t.Errorf("replay context hash rejection log missing request_id: got %v, want %q (msg=%q)", got, reqID, entry.Message)
			}
		}
	}
	if !sawLedger {
		t.Error("expected antigravity replay ledger debug log")
	}
	if !sawContextHashReject {
		t.Error("expected antigravity replay context hash rejection debug log")
	}
}

func TestIssue9281_AntigravityExecuteStreamPreFirstChunkCancelDiagnostics(t *testing.T) {
	t.Run("awaiting_response_headers", func(t *testing.T) {
		hook := installIssue9281DebugHook(t)
		const reqID = "019b9281-0000-7000-8000-aaaa1111bbbb"

		reqCtx, cancel := context.WithCancel(logging.WithRequestID(context.Background(), reqID))
		defer cancel()

		started := make(chan struct{})
		reqCtx = context.WithValue(reqCtx, "cliproxy.roundtripper", roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			close(started)
			<-req.Context().Done()
			return nil, req.Context().Err()
		}))

		go func() {
			<-started
			cancel()
		}()

		auth := newIssue9281TestAuth("ag-9281-hdr-cancel")
		payload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		exec := NewAntigravityExecutor(&config.Config{})
		_, errStream := exec.ExecuteStream(reqCtx, auth, cliproxyexecutor.Request{
			Model:   "gemini-4-helium",
			Payload: payload,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			ResponseFormat:  sdktranslator.FormatAntigravity,
			OriginalRequest: payload,
			Stream:          true,
		})
		if !errors.Is(errStream, context.Canceled) {
			t.Fatalf("ExecuteStream() error = %v, want context.Canceled", errStream)
		}

		var matched *log.Entry
		for _, entry := range hook.AllEntries() {
			if strings.Contains(entry.Message, "stream canceled before first chunk") {
				matched = entry
				break
			}
		}
		if matched == nil {
			t.Fatalf("expected pre-first-chunk cancellation log, got %d entries", len(hook.AllEntries()))
		}
		if got := matched.Data["request_id"]; got != reqID {
			t.Errorf("request_id = %v, want %q", got, reqID)
		}
		for _, want := range []string{
			"phase=awaiting_response_headers",
			"http_status=0",
			"saw_upstream_json=false",
			"emitted_to_client=false",
			"elapsed=",
			"model=",
			"auth_index=idx-ag-9281-hdr-cancel",
			"attempt=1",
			"reason=context canceled",
		} {
			if !strings.Contains(matched.Message, want) {
				t.Errorf("log message %q missing %q", matched.Message, want)
			}
		}
		if strings.Contains(matched.Message, "streamGenerateContent") || strings.Contains(matched.Message, "https://") {
			t.Errorf("log message leaked upstream URL: %q", matched.Message)
		}
	})

	t.Run("headers_received_awaiting_first_frame", func(t *testing.T) {
		hook := installIssue9281DebugHook(t)
		const reqID = "019b9281-0000-7000-8000-cccc2222dddd"

		reqCtx, cancel := context.WithCancel(logging.WithRequestID(context.Background(), reqID))
		defer cancel()

		reading := make(chan struct{})
		reqCtx = context.WithValue(reqCtx, "cliproxy.roundtripper", roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			_, _ = io.ReadAll(req.Body)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body: &issue9281BlockingStreamBody{
					ctx:       req.Context(),
					readingCh: reading,
				},
			}, nil
		}))

		go func() {
			<-reading
			cancel()
		}()

		auth := newIssue9281TestAuth("ag-9281-frame-cancel")
		payload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		exec := NewAntigravityExecutor(&config.Config{})
		res, errStream := exec.ExecuteStream(reqCtx, auth, cliproxyexecutor.Request{
			Model:   "gemini-4-helium",
			Payload: payload,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			ResponseFormat:  sdktranslator.FormatAntigravity,
			OriginalRequest: payload,
			Stream:          true,
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v, want nil with canceled chunk", errStream)
		}
		for range res.Chunks {
		}

		var matched *log.Entry
		for _, entry := range hook.AllEntries() {
			if strings.Contains(entry.Message, "stream canceled before first chunk") {
				matched = entry
				break
			}
		}
		if matched == nil {
			t.Fatalf("expected pre-first-chunk cancellation log, got %d entries", len(hook.AllEntries()))
		}
		if got := matched.Data["request_id"]; got != reqID {
			t.Errorf("request_id = %v, want %q", got, reqID)
		}
		for _, want := range []string{
			"phase=headers_received_awaiting_first_frame",
			"http_status=200",
			"saw_upstream_json=false",
			"emitted_to_client=false",
			"elapsed=",
			"model=",
			"auth_index=idx-ag-9281-frame-cancel",
			"attempt=1",
			"reason=context canceled",
		} {
			if !strings.Contains(matched.Message, want) {
				t.Errorf("log message %q missing %q", matched.Message, want)
			}
		}
	})

	t.Run("no_pre_first_chunk_log_after_first_chunk_emitted", func(t *testing.T) {
		hook := installIssue9281DebugHook(t)
		const reqID = "019b9281-0000-7000-8000-eeee3333ffff"

		reqCtx, cancel := context.WithCancel(logging.WithRequestID(context.Background(), reqID))
		defer cancel()

		readingAfterFirst := make(chan struct{})
		firstFrame := []byte("data: " + `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"hello"}]}}]}}` + "\n\n")
		reqCtx = context.WithValue(reqCtx, "cliproxy.roundtripper", roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			_, _ = io.ReadAll(req.Body)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body: &issue9281BlockingStreamBody{
					ctx:       req.Context(),
					initial:   firstFrame,
					readingCh: readingAfterFirst,
				},
			}, nil
		}))

		auth := newIssue9281TestAuth("ag-9281-after-first")
		payload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		exec := NewAntigravityExecutor(&config.Config{})
		res, errStream := exec.ExecuteStream(reqCtx, auth, cliproxyexecutor.Request{
			Model:   "gemini-4-helium",
			Payload: payload,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			ResponseFormat:  sdktranslator.FormatAntigravity,
			OriginalRequest: payload,
			Stream:          true,
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}

		firstChunk, ok := <-res.Chunks
		if !ok || firstChunk.Err != nil || len(firstChunk.Payload) == 0 {
			t.Fatalf("expected valid first chunk, got ok=%t err=%v payload=%q", ok, firstChunk.Err, firstChunk.Payload)
		}
		<-readingAfterFirst
		cancel()
		for range res.Chunks {
		}

		for _, entry := range hook.AllEntries() {
			if strings.Contains(entry.Message, "stream canceled before first chunk") {
				t.Fatalf("unexpected pre-first-chunk cancellation log after chunk emission: %q", entry.Message)
			}
		}
	})

	t.Run("retry_backoff_preserves_http_status", func(t *testing.T) {
		hook := installIssue9281DebugHook(t)
		const reqID = "019b9281-0000-7000-8000-555566667777"

		reqCtx, cancel := context.WithCancel(logging.WithRequestID(context.Background(), reqID))
		defer cancel()

		installFakeTPUSleeper(t, func(ctx context.Context, _ time.Duration) error {
			cancel()
			return ctx.Err()
		})

		reqCtx = context.WithValue(reqCtx, "cliproxy.roundtripper", roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			_, _ = io.ReadAll(req.Body)
			return &http.Response{
				StatusCode: http.StatusServiceUnavailable,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"error":{"code":503,"message":"PREFILL_QUEUE_OVERLOADED","status":"UNAVAILABLE"}}`)),
			}, nil
		}))

		auth := newIssue9281TestAuth("ag-9281-backoff-cancel")
		payload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		exec := NewAntigravityExecutor(&config.Config{})
		_, errStream := exec.ExecuteStream(reqCtx, auth, cliproxyexecutor.Request{
			Model:   "gemini-4-helium",
			Payload: payload,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			ResponseFormat:  sdktranslator.FormatAntigravity,
			OriginalRequest: payload,
			Stream:          true,
		})
		if !errors.Is(errStream, context.Canceled) {
			t.Fatalf("ExecuteStream() error = %v, want context.Canceled", errStream)
		}

		var matched *log.Entry
		for _, entry := range hook.AllEntries() {
			if strings.Contains(entry.Message, "stream canceled before first chunk") {
				matched = entry
				break
			}
		}
		if matched == nil {
			t.Fatalf("expected pre-first-chunk cancellation log, got %d entries", len(hook.AllEntries()))
		}
		if got := matched.Data["request_id"]; got != reqID {
			t.Errorf("request_id = %v, want %q", got, reqID)
		}
		for _, want := range []string{
			"phase=retry_backoff",
			"http_status=503",
			"saw_upstream_json=false",
			"emitted_to_client=false",
			"auth_index=idx-ag-9281-backoff-cancel",
			"attempt=1",
			"reason=context canceled",
		} {
			if !strings.Contains(matched.Message, want) {
				t.Errorf("log message %q missing %q", matched.Message, want)
			}
		}
	})

	t.Run("no_false_positive_when_caller_cancels_after_upstream_error", func(t *testing.T) {
		hook := installIssue9281DebugHook(t)
		const reqID = "019b9281-0000-7000-8000-888899990000"

		reqCtx, cancel := context.WithCancel(logging.WithRequestID(context.Background(), reqID))
		defer cancel()

		reqCtx = context.WithValue(reqCtx, "cliproxy.roundtripper", roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			_, _ = io.ReadAll(req.Body)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		}))

		auth := newIssue9281TestAuth("ag-9281-upstream-err")
		payload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		exec := NewAntigravityExecutor(&config.Config{})
		res, errStream := exec.ExecuteStream(reqCtx, auth, cliproxyexecutor.Request{
			Model:   "gemini-4-helium",
			Payload: payload,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			ResponseFormat:  sdktranslator.FormatAntigravity,
			OriginalRequest: payload,
			Stream:          true,
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		var sawErr bool
		for chunk := range res.Chunks {
			if chunk.Err != nil {
				sawErr = true
				// Simulate conductor cancelling the attempt immediately upon receiving the upstream error chunk.
				cancel()
			}
		}
		if !sawErr {
			t.Fatal("expected upstream zero-output error chunk")
		}
		for _, entry := range hook.AllEntries() {
			if strings.Contains(entry.Message, "stream canceled before first chunk") {
				t.Fatalf("unexpected pre-first-chunk cancellation log after upstream error: %q", entry.Message)
			}
		}
	})

	t.Run("in_band_401_auth_refresh_preserves_http_status", func(t *testing.T) {
		hook := installIssue9281DebugHook(t)
		const reqID = "019b9281-0000-7000-8000-123456789abc"

		reqCtx, cancel := context.WithCancel(logging.WithRequestID(context.Background(), reqID))
		defer cancel()

		reqCtx = context.WithValue(reqCtx, "cliproxy.roundtripper", roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			_, _ = io.ReadAll(req.Body)
			if req.URL.String() == "https://oauth2.googleapis.com/token" {
				cancel()
				return nil, context.Canceled
			}
			sse := "data: " + `{"error":{"code":401,"message":"UNAUTHENTICATED","status":"UNAUTHENTICATED"}}` + "\n\n"
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(sse)),
			}, nil
		}))

		auth := newIssue9281TestAuth("ag-9281-inband-401")
		auth.Metadata["refresh_token"] = "refresh-tok-9281"
		payload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		exec := NewAntigravityExecutor(&config.Config{})
		res, errStream := exec.ExecuteStream(reqCtx, auth, cliproxyexecutor.Request{
			Model:   "gemini-4-helium",
			Payload: payload,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			ResponseFormat:  sdktranslator.FormatAntigravity,
			OriginalRequest: payload,
			Stream:          true,
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		for range res.Chunks {
		}

		var matched *log.Entry
		for _, entry := range hook.AllEntries() {
			if strings.Contains(entry.Message, "stream canceled before first chunk") {
				matched = entry
				break
			}
		}
		if matched == nil {
			t.Fatalf("expected pre-first-chunk cancellation log, got %d entries", len(hook.AllEntries()))
		}
		if got := matched.Data["request_id"]; got != reqID {
			t.Errorf("request_id = %v, want %q", got, reqID)
		}
		for _, want := range []string{
			"phase=refreshing_auth_after_401",
			"http_status=200",
			"saw_upstream_json=true",
			"emitted_to_client=false",
			"auth_index=idx-ag-9281-inband-401",
			"attempt=1",
			"reason=context canceled",
		} {
			if !strings.Contains(matched.Message, want) {
				t.Errorf("log message %q missing %q", matched.Message, want)
			}
		}
	})
}
