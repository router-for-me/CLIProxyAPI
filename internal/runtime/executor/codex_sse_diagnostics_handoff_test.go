package executor

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
	"github.com/sirupsen/logrus/hooks/test"
)

func TestCodexExecutorStreamDiagnosticsPreservesEventsAcrossBootstrapHandoff(t *testing.T) {
	hook := test.NewGlobal()
	defer hook.Reset()
	prevLevel := log.GetLevel()
	log.SetLevel(log.DebugLevel)
	defer log.SetLevel(prevLevel)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		// First delta releases bootstrap buffering; EOF immediately follows with no terminal event.
		_, _ = io.WriteString(w, "data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"model\":\"gpt-5\"}}\n\n")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"delta\":\"hi\"}\n\n")
	}))
	defer srv.Close()

	cfg := &config.Config{Codex: config.CodexConfig{StreamBootstrapBuffering: true}}
	exec := NewCodexExecutor(cfg)
	auth := &cliproxyauth.Auth{
		ID:       "codex-test",
		Provider: "codex",
		Attributes: map[string]string{
			"api_key":  "test-key",
			"base_url": srv.URL,
		},
	}
	res, err := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "gpt-5",
		Payload: []byte(`{"model":"gpt-5","input":"hi","stream":true}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FromString("openai-response"), Stream: true})
	if err != nil {
		t.Fatalf("ExecuteStream() error = %v", err)
	}
	for range res.Chunks {
	}

	var found *log.Entry
	for _, e := range hook.Entries {
		if e.Message == "codex SSE ended without terminal event" {
			entry := e
			found = &entry
		}
	}
	if found == nil {
		t.Fatalf("expected diagnostics warning entry, got %d entries", len(hook.Entries))
	}
	if got, _ := found.Data["events"].(int); got < 2 {
		t.Fatalf("events = %v, want >= 2 (bootstrap events preserved across handoff)", found.Data["events"])
	}
	if got := found.Data["last_event_type"]; got != "response.output_text.delta" {
		t.Fatalf("last_event_type = %v, want response.output_text.delta", got)
	}
}
