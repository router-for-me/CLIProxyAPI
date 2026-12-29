package executor

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/codex/openai/responses"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type codexCompactionUsageCapture struct {
	authPrefix string
	records    chan usage.Record
}

func (c *codexCompactionUsageCapture) HandleUsage(_ context.Context, record usage.Record) {
	if c == nil || !strings.HasPrefix(record.AuthID, c.authPrefix) {
		return
	}
	select {
	case c.records <- record:
	default:
	}
}

func TestCodexCompletedCompactionWithoutTextStopsFallback(t *testing.T) {
	const model = "synthetic-compaction-model"
	modes := []struct {
		name   string
		stream bool
	}{
		{name: "non-stream", stream: false},
		{name: "stream", stream: true},
	}

	for _, mode := range modes {
		for _, accounts := range []int{1, 2} {
			t.Run(fmt.Sprintf("%s/accounts=%d", mode.name, accounts), func(t *testing.T) {
				var calls atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					calls.Add(1)
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = fmt.Fprint(w, `data: {"type":"response.completed","response":{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"refusal","refusal":"Cannot summarize."}]}],"usage":{"input_tokens":14,"output_tokens":8,"total_tokens":22}}}`+"\n\n")
				}))
				defer server.Close()

				authPrefix := fmt.Sprintf("synthetic-account-%s-%d-", mode.name, accounts)
				usageCap := &codexCompactionUsageCapture{
					authPrefix: authPrefix,
					records:    make(chan usage.Record, 4),
				}
				usage.RegisterNamedPlugin(t.Name(), usageCap)
				t.Cleanup(func() {
					usage.RegisterNamedPlugin(t.Name(), malformedFunctionCallUsageNoop{})
				})

				manager := cliproxyauth.NewManager(nil, &cliproxyauth.RoundRobinSelector{}, nil)
				manager.SetRetryConfig(0, 0, 0)
				manager.RegisterExecutor(NewCodexExecutor(&config.Config{CodexKey: []config.CodexKey{{
					BaseURL: server.URL,
					Models:  []config.CodexModel{{Name: model, IsCompat: true}},
				}}}))
				for i := range accounts {
					account := &cliproxyauth.Auth{
						ID:         fmt.Sprintf("%s%d", authPrefix, i),
						Provider:   "codex",
						Status:     cliproxyauth.StatusActive,
						Attributes: map[string]string{"base_url": server.URL},
					}
					if _, err := manager.Register(cliproxyauth.WithSkipPersist(t.Context()), account); err != nil {
						t.Fatal(err)
					}
					registry.GetGlobalRegistry().RegisterClient(account.ID, account.Provider, []*registry.ModelInfo{{ID: model}})
					t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(account.ID) })
				}

				req := cliproxyexecutor.Request{
					Model:   model,
					Payload: []byte(`{"model":"synthetic-compaction-model","input":[{"type":"message","role":"user","content":"hello"},{"type":"compaction_trigger"}]}`),
				}
				opts := cliproxyexecutor.Options{
					SourceFormat: sdktranslator.FormatOpenAIResponse,
					Stream:       mode.stream,
				}

				var err error
				if mode.stream {
					var streamRes *cliproxyexecutor.StreamResult
					streamRes, err = manager.ExecuteStream(t.Context(), []string{"codex"}, req, opts)
					if err == nil && streamRes != nil {
						for chunk := range streamRes.Chunks {
							if chunk.Err != nil {
								err = chunk.Err
							}
						}
					}
				} else {
					_, err = manager.Execute(t.Context(), []string{"codex"}, req, opts)
				}

				var status interface{ StatusCode() int }
				if !errors.As(err, &status) || status.StatusCode() != http.StatusBadGateway || err.Error() != "extract summary: no summary text found in upstream response" {
					t.Fatalf("unexpected error: %v", err)
				}
				if got := calls.Load(); got != 1 {
					t.Errorf("model calls = %d, want 1", got)
				}
				if !cliproxyauth.IsRequestStopError(err) {
					t.Fatalf("expected request-stop error after completed compaction response, got %T (%v)", err, err)
				}

				select {
				case rec := <-usageCap.records:
					if !rec.Failed {
						t.Fatalf("usage record Failed = false, want true; rec=%+v", rec)
					}
					if rec.Detail.InputTokens != 14 || rec.Detail.OutputTokens != 8 || rec.Detail.TotalTokens != 22 {
						t.Fatalf("usage detail = %+v, want input=14 output=8 total=22", rec.Detail)
					}
				case <-time.After(3 * time.Second):
					t.Fatal("timed out waiting for usage record")
				}
				select {
				case extra := <-usageCap.records:
					t.Fatalf("unexpected extra usage record: %+v", extra)
				default:
				}
			})
		}
	}
}
