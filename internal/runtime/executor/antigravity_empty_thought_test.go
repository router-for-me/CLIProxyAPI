package executor

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestAntigravityExecuteDropsEmptyThoughtParts(t *testing.T) {
	signature := strings.Repeat("s", 128)
	tests := []struct {
		name  string
		parts string
		want  string
	}{
		{
			name:  "googleSearch answer behind empty thoughts",
			parts: `{"thought":true,"text":""},{"thought":true,"text":""},{"text":"answer"}`,
			want:  `[{"text":"answer"}]`,
		},
		{
			name:  "thoughts with text or a signature are kept",
			parts: `{"thought":true,"text":"plan"},{"thought":true,"text":"","thoughtSignature":"` + signature + `"},{"text":"answer"}`,
			want:  `[{"thought":true,"text":"plan"},{"thought":true,"text":"","thoughtSignature":"` + signature + `"},{"text":"answer"}]`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := `{"response":{"candidates":[{"content":{"role":"model","parts":[` + tt.parts + `]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":1,"totalTokenCount":4},"modelVersion":"gemini-3.1-flash-lite"}}`
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				if !strings.HasSuffix(r.URL.Path, ":generateContent") {
					t.Errorf("request path = %q, want :generateContent", r.URL.Path)
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(body)),
				}, nil
			}))
			auth := &cliproxyauth.Auth{
				ID:       "auth-empty-thought",
				Provider: "antigravity",
				Metadata: map[string]any{
					"access_token":  "token",
					"refresh_token": "refresh",
					"project_id":    "project-1",
					"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
				},
			}
			resp, errExecute := NewAntigravityExecutor(&config.Config{}).Execute(ctx, auth, cliproxyexecutor.Request{
				Model:   "gemini-3.1-flash-lite",
				Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"query"}]}],"tools":[{"googleSearch":{}}]}`),
			}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini})
			if errExecute != nil {
				t.Fatalf("Execute() error = %v", errExecute)
			}
			if got := ojson.GetBytes(resp.Payload, "candidates.0.content.parts").Raw; got != tt.want {
				t.Fatalf("parts = %s, want %s", got, tt.want)
			}
		})
	}
}
