package pluginhost

import (
	"context"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

func TestExecutorAdapterLogsStaticSelection(t *testing.T) {
	logger := log.StandardLogger()
	previousLevel := logger.GetLevel()
	previousHooks := logger.ReplaceHooks(make(log.LevelHooks))
	hook := logtest.NewLocal(logger)
	t.Cleanup(func() {
		logger.ReplaceHooks(previousHooks)
		logger.SetLevel(previousLevel)
	})

	for _, operation := range []string{"execute", "stream", "count_tokens"} {
		for _, tc := range []struct {
			name      string
			level     log.Level
			auth      *coreauth.Auth
			requestID string
			wantLog   bool
		}{
			{name: "static", level: log.DebugLevel, requestID: "req-acp-log", wantLog: true},
			{name: "without_request_id", level: log.DebugLevel, wantLog: true},
			{name: "debug_disabled", level: log.InfoLevel},
			{name: "credential_selected", level: log.DebugLevel, auth: &coreauth.Auth{ID: "auth-1", Provider: "plugin-provider"}},
		} {
			t.Run(operation+"/"+tc.name, func(t *testing.T) {
				hook.Reset()
				logger.SetLevel(tc.level)
				chunks := make(chan pluginapi.ExecutorStreamChunk)
				close(chunks)
				called := false
				checkSelection := func() {
					called = true
					count := 0
					selectionIdx := -1
					thinkingIdx := -1
					for idx, entry := range hook.AllEntries() {
						if strings.HasPrefix(entry.Message, "thinking:") && thinkingIdx == -1 {
							thinkingIdx = idx
						}
						if !strings.HasPrefix(entry.Message, "Use plugin executor ") {
							continue
						}
						selectionIdx = idx
						count++
						const expected = "Use plugin executor plugin=cpa-acp provider=plugin-provider for model gemini-4-hydrogen"
						if entry.Level != log.DebugLevel || entry.Message != expected {
							t.Errorf("unexpected selection log: %v", entry)
						}
						if tc.requestID != "" && entry.Data["request_id"] != tc.requestID {
							t.Errorf("request_id = %v, want %s", entry.Data["request_id"], tc.requestID)
						}
						if tc.requestID == "" {
							if _, exists := entry.Data["request_id"]; exists {
								t.Error("selection log has an empty request_id field")
							}
						}
					}
					wantCount := 0
					if tc.wantLog {
						wantCount = 1
					}
					if count != wantCount {
						t.Errorf("selection log count before execution = %d, want %d", count, wantCount)
					}
					if tc.wantLog && (thinkingIdx == -1 || selectionIdx > thinkingIdx) {
						t.Errorf("selection log index = %d, thinking log index = %d, want selection before thinking", selectionIdx, thinkingIdx)
					}
				}
				adapter := newCurrentExecutorAdapterForTest(New(), "cpa-acp", &fakeExecutor{
					identifier: "plugin-provider",
					execute: func(context.Context, pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
						checkSelection()
						return pluginapi.ExecutorResponse{Payload: []byte(`{"choices":[]}`)}, nil
					},
					executeStream: func(context.Context, pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
						checkSelection()
						return pluginapi.ExecutorStreamResponse{Chunks: chunks}, nil
					},
					countTokens: func(context.Context, pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
						checkSelection()
						return pluginapi.ExecutorResponse{Payload: []byte(`{"total_tokens":3}`)}, nil
					},
				}, []sdktranslator.Format{sdktranslator.FormatOpenAI}, []sdktranslator.Format{sdktranslator.FormatOpenAI})
				ctx := context.Background()
				if tc.requestID != "" {
					ctx = logging.WithRequestID(ctx, tc.requestID)
				}
				req := coreexecutor.Request{Model: "gemini-4-hydrogen", Payload: []byte(`{"messages":[]}`)}
				opts := coreexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI, ResponseFormat: sdktranslator.FormatOpenAI}
				var err error
				switch operation {
				case "execute":
					_, err = adapter.Execute(ctx, tc.auth, req, opts)
				case "stream":
					opts.Stream = true
					var result *coreexecutor.StreamResult
					result, err = adapter.ExecuteStream(ctx, tc.auth, req, opts)
					if err == nil {
						for range result.Chunks {
						}
					}
				case "count_tokens":
					_, err = adapter.CountTokens(ctx, tc.auth, req, opts)
				}
				if err != nil {
					t.Fatalf("execution error = %v", err)
				}
				if !called {
					t.Fatal("plugin executor was not called")
				}
			})
		}
	}
}
