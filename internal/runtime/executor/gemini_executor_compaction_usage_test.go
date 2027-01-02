package executor

import (
	"context"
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

type geminiCompactionUsageSink struct {
	authID  string
	records chan usage.Record
}

func (s *geminiCompactionUsageSink) HandleUsage(_ context.Context, record usage.Record) {
	if record.AuthID == s.authID {
		s.records <- record
	}
}

func TestGeminiExecutorCompactionInvalidSummaryRecordsFailedUsage(t *testing.T) {
	payload := []byte(`{"model":"my-gemini-model","stream":true,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"Remember XYZ."}]},{"type":"compaction_trigger"}]}`)
	for _, tc := range []struct{ name, part, finishReason string }{
		{"max tokens", `{"text":"Partial summary"}`, "MAX_TOKENS"}, // already recorded correctly
		{"function call", `{"functionCall":{"name":"read_file","args":{"path":"a.go"}}}`, "STOP"},
		{"whitespace only", `{"text":"   \n  "}`, "STOP"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[`+tc.part+`]},"finishReason":"`+tc.finishReason+`"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}`)
			}))
			defer server.Close()

			sink := &geminiCompactionUsageSink{authID: t.Name(), records: make(chan usage.Record, 4)}
			usage.RegisterPlugin(sink)
			auth := &cliproxyauth.Auth{ID: sink.authID, Provider: "gemini", Attributes: map[string]string{"api_key": "test-key", "base_url": server.URL}}
			_, errStream := NewGeminiExecutor(&config.Config{}).ExecuteStream(context.Background(), auth,
				cliproxyexecutor.Request{Model: "my-gemini-model", Payload: payload},
				cliproxyexecutor.Options{Stream: true, SourceFormat: sdktranslator.FormatOpenAIResponse, ResponseFormat: sdktranslator.FormatOpenAIResponse, OriginalRequest: payload})
			if status, ok := errStream.(interface{ StatusCode() int }); !ok || status.StatusCode() != http.StatusBadGateway {
				t.Fatalf("error = %v, want status 502", errStream)
			}
			select {
			case record := <-sink.records:
				if !record.Failed || record.Detail.TotalTokens != 15 {
					t.Errorf("client got 502, usage record has Failed = %t, TotalTokens = %d; want true, 15", record.Failed, record.Detail.TotalTokens)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("no usage record")
			}
			select {
			case record := <-sink.records:
				t.Errorf("unexpected second usage record: Failed = %t", record.Failed)
			case <-time.After(100 * time.Millisecond):
			}
		})
	}
}
