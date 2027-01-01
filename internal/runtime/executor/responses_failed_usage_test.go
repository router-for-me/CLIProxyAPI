package executor

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type failedUsageCapture struct {
	authID  string
	records chan usage.Record
}

func (c *failedUsageCapture) HandleUsage(_ context.Context, record usage.Record) {
	if record.AuthID == c.authID {
		c.records <- record
	}
}

type failedUsageNoop struct{}

func (failedUsageNoop) HandleUsage(context.Context, usage.Record) {}

func registerFailedUsageCapture(t *testing.T, authID string) chan usage.Record {
	t.Helper()
	ch := make(chan usage.Record, 4)
	usage.RegisterNamedPlugin(t.Name(), &failedUsageCapture{authID: authID, records: ch})
	t.Cleanup(func() {
		usage.RegisterNamedPlugin(t.Name(), failedUsageNoop{})
	})
	return ch
}

func waitFailedUsageRecord(t *testing.T, ch chan usage.Record) usage.Record {
	t.Helper()
	select {
	case rec := <-ch:
		return rec
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for usage record")
		return usage.Record{}
	}
}

func TestKimiExecutorResponsesStatusFailedPublishesUsageAndError(t *testing.T) {
	authID := t.Name()
	records := registerFailedUsageCapture(t, authID)
	usage.StartDefault(context.Background())

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"id":"resp_fail","object":"response","status":"failed","error":{"code":"server_error","message":"boom","status":503},"usage":{"input_tokens":12,"output_tokens":3,"total_tokens":15}}`)
	}))
	defer srv.Close()

	exec := NewKimiExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{ID: authID, Provider: "kimi", Attributes: map[string]string{"api_key": "test-key", "base_url": srv.URL}}
	_, err := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "kimi-k3",
		Payload: []byte(`{"model":"kimi-k3","input":"hi"}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse})
	if err == nil {
		t.Fatal("expected error for status=failed response, got nil")
	}
	rec := waitFailedUsageRecord(t, records)
	if !rec.Failed {
		t.Fatalf("expected Failed=true, got %+v", rec)
	}
	if rec.Detail.InputTokens != 12 || rec.Detail.OutputTokens != 3 || rec.Detail.TotalTokens != 15 {
		t.Fatalf("unexpected usage detail: %+v", rec.Detail)
	}
}

func TestKimiExecutorResponsesStreamFailedPublishesUsageAndError(t *testing.T) {
	authID := t.Name()
	records := registerFailedUsageCapture(t, authID)
	usage.StartDefault(context.Background())

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp_fail\",\"status\":\"failed\",\"error\":{\"code\":\"server_error\",\"message\":\"boom\"},\"usage\":{\"input_tokens\":21,\"output_tokens\":4,\"total_tokens\":25}}}\n\n")
	}))
	defer srv.Close()

	exec := NewKimiExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{ID: authID, Provider: "kimi", Attributes: map[string]string{"api_key": "test-key", "base_url": srv.URL}}
	res, err := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "kimi-k3",
		Payload: []byte(`{"model":"kimi-k3","input":"hi","stream":true}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse, Stream: true})
	if err != nil {
		t.Fatalf("ExecuteStream() error = %v", err)
	}
	var sawErr bool
	for chunk := range res.Chunks {
		if chunk.Err != nil {
			sawErr = true
		}
	}
	if !sawErr {
		t.Fatal("expected stream error chunk for response.failed")
	}
	rec := waitFailedUsageRecord(t, records)
	if !rec.Failed {
		t.Fatalf("expected Failed=true, got %+v", rec)
	}
	if rec.Detail.InputTokens != 21 || rec.Detail.OutputTokens != 4 || rec.Detail.TotalTokens != 25 {
		t.Fatalf("unexpected usage detail: %+v", rec.Detail)
	}
}

func TestXAIWebsocketsExecutorResponseFailedPublishesUsage(t *testing.T) {
	authID := t.Name()
	records := registerFailedUsageCapture(t, authID)
	usage.StartDefault(context.Background())

	releaseServer := make(chan struct{})
	defer close(releaseServer)

	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, errUp := upgrader.Upgrade(w, r, nil)
		if errUp != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _, errRead := conn.ReadMessage()
		if errRead != nil {
			return
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.failed","sequence_number":5,"response":{"id":"resp_ws_fail","status":"failed","output":[{"type":"message","id":"msg_1","role":"assistant","content":[{"type":"output_text","text":"partial"}]}],"error":{"type":"rate_limit_error","code":"rate_limit_exceeded","message":"ws rate limit"},"usage":{"input_tokens":31,"output_tokens":7,"total_tokens":38}}}`))
		<-releaseServer
	}))
	defer srv.Close()

	exec := NewXAIWebsocketsExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		ID:       authID,
		Provider: "xai",
		Attributes: map[string]string{
			"api_key":  "test-key",
			"base_url": strings.Replace(srv.URL, "http://", "ws://", 1),
		},
	}
	headers := http.Header{"X-Session-Id": []string{"sess-ws-fail"}}
	res, err := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "grok-4",
		Payload: []byte(`{"model":"grok-4","input":"hi","stream":true}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse, Headers: headers, Stream: true})
	if err != nil {
		t.Fatalf("ExecuteStream() error = %v", err)
	}
	var output strings.Builder
	var gotErr error
	for chunk := range res.Chunks {
		if len(chunk.Payload) > 0 {
			output.Write(chunk.Payload)
		}
		if chunk.Err != nil {
			gotErr = chunk.Err
		}
	}
	if gotErr == nil {
		t.Fatal("expected StreamChunk.Err so auth conductor records failure instead of success")
	}
	status, okStatus := gotErr.(interface{ StatusCode() int })
	if !okStatus || status.StatusCode() != http.StatusTooManyRequests {
		t.Fatalf("StreamChunk.Err status = %#v, want 429", gotErr)
	}
	envelope := output.String()
	for _, want := range []string{`"type":"response.failed"`, `"id":"resp_ws_fail"`, `"partial"`, `"total_tokens":38`, `"sequence_number":5`} {
		if !strings.Contains(envelope, want) {
			t.Fatalf("forwarded response.failed envelope missing %s: %s", want, envelope)
		}
	}
	rec := waitFailedUsageRecord(t, records)
	if !rec.Failed {
		t.Fatalf("expected Failed=true, got %+v", rec)
	}
	if rec.Fail.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("expected StatusCode=429 from semantic rate_limit_exceeded, got %+v", rec.Fail)
	}
	if rec.Detail.InputTokens != 31 || rec.Detail.OutputTokens != 7 || rec.Detail.TotalTokens != 38 {
		t.Fatalf("unexpected usage detail: %+v", rec.Detail)
	}
}

func TestXAIWebsocketsExecutorTopLevelResponseFailedPreservesBootstrapErrorAndUsage(t *testing.T) {
	authID := t.Name()
	records := registerFailedUsageCapture(t, authID)
	usage.StartDefault(context.Background())

	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, errUp := upgrader.Upgrade(w, r, nil)
		if errUp != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _, errRead := conn.ReadMessage()
		if errRead != nil {
			return
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.failed","status":429,"error":{"code":"subscription:free-usage-exhausted","message":"You've used all the included free usage for now."},"response":{"usage":{"input_tokens":19,"output_tokens":2,"total_tokens":21}}}`))
	}))
	defer srv.Close()

	exec := NewXAIWebsocketsExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		ID:       authID,
		Provider: "xai",
		Attributes: map[string]string{
			"api_key":  "test-key",
			"base_url": strings.Replace(srv.URL, "http://", "ws://", 1),
		},
	}
	headers := http.Header{"X-Session-Id": []string{"sess-ws-top-fail"}}
	res, err := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "grok-4",
		Payload: []byte(`{"model":"grok-4","input":"hi","stream":true}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse, Headers: headers, Stream: true})
	if err != nil {
		t.Fatalf("ExecuteStream() error = %v", err)
	}
	var gotErr error
	for chunk := range res.Chunks {
		if len(chunk.Payload) > 0 {
			t.Fatalf("expected no premature payload before bootstrap error handling, got %s", chunk.Payload)
		}
		if chunk.Err != nil {
			gotErr = chunk.Err
		}
	}
	if gotErr == nil {
		t.Fatal("expected StreamChunk.Err for top-level response.failed error")
	}
	status, okStatus := gotErr.(interface{ StatusCode() int })
	if !okStatus || status.StatusCode() != http.StatusTooManyRequests {
		t.Fatalf("status = %#v, want 429", gotErr)
	}
	retryable, okRetry := gotErr.(interface{ RetryAfter() *time.Duration })
	if !okRetry || retryable.RetryAfter() == nil || *retryable.RetryAfter() != 24*time.Hour {
		t.Fatalf("expected 24h RetryAfter, got %#v", gotErr)
	}
	rec := waitFailedUsageRecord(t, records)
	if !rec.Failed || rec.Detail.InputTokens != 19 || rec.Detail.OutputTokens != 2 || rec.Detail.TotalTokens != 21 {
		t.Fatalf("unexpected usage record: %+v", rec)
	}
}
