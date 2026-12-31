package executor

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type claudeCompactionValidationSink struct {
	authID  string
	records chan usage.Record
}

func (s *claudeCompactionValidationSink) HandleUsage(_ context.Context, record usage.Record) {
	if record.AuthID == s.authID {
		s.records <- record
	}
}

func TestClaudeExecutorCompactionValidatesSummary(t *testing.T) {
	payload := []byte(`{"model":"claude-opus-5-6","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"Remember XYZ."}]},{"type":"compaction_trigger"}]}`)
	cases := []struct {
		name, content, stop string
		fail                bool
	}{
		{"complete", `{"type":"text","text":"Complete summary"}`, "end_turn", false},
		{"stop sequence", `{"type":"text","text":"Complete summary"}`, "stop_sequence", false},
		{"thinking", `{"type":"thinking","thinking":"Reasoning","signature":"sig"},{"type":"text","text":"Complete summary"}`, "end_turn", false},
		{"truncated", `{"type":"text","text":"Partial summary"}`, "max_tokens", true},
		{"context exceeded", `{"type":"text","text":"Partial summary"}`, "model_context_window_exceeded", true},
		{"whitespace", `{"type":"text","text":" \n "}`, "end_turn", true},
		{"tool call", `{"type":"tool_use","id":"t1","name":"read_file","input":{}}`, "tool_use", true},
	}
	for _, stream := range []bool{false, true} {
		for _, tc := range cases {
			t.Run(fmt.Sprintf("%s/stream_%t", tc.name, stream), func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-6","content":[`+tc.content+`],"stop_reason":"`+tc.stop+`","usage":{"input_tokens":10,"output_tokens":5}}`)
				}))
				defer server.Close()
				sink := &claudeCompactionValidationSink{authID: t.Name(), records: make(chan usage.Record, 4)}
				usage.RegisterPlugin(sink)
				auth := &cliproxyauth.Auth{ID: sink.authID, Provider: "claude", Attributes: map[string]string{"api_key": "test", "base_url": server.URL}}
				e := NewClaudeExecutor(&config.Config{})
				req := cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: payload}
				opts := cliproxyexecutor.Options{Stream: stream, SourceFormat: sdktranslator.FormatOpenAIResponse, ResponseFormat: sdktranslator.FormatOpenAIResponse, OriginalRequest: payload}
				var err error
				if stream {
					_, err = e.ExecuteStream(context.Background(), auth, req, opts)
				} else {
					_, err = e.Execute(context.Background(), auth, req, opts)
				}
				if tc.fail {
					if status, ok := err.(interface{ StatusCode() int }); !ok || status.StatusCode() != http.StatusBadGateway {
						t.Errorf("error = %v, want status 502", err)
					}
				} else if err != nil {
					t.Errorf("unexpected error: %v", err)
				}
				select {
				case record := <-sink.records:
					if record.Failed != tc.fail || record.Detail.TotalTokens != 15 {
						t.Errorf("usage Failed = %t, TotalTokens = %d; want %t, 15", record.Failed, record.Detail.TotalTokens, tc.fail)
					}
				case <-time.After(2 * time.Second):
					t.Fatal("no usage record")
				}
				select {
				case record := <-sink.records:
					t.Errorf("unexpected second usage record: Failed = %t", record.Failed)
				default:
				}
			})
		}
	}
}
