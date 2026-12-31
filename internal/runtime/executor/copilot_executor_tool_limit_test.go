package executor

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	tr "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestCopilotGeminiToolLimitAfterTranslationAndPayloadRules(t *testing.T) {
	for _, tc := range []struct {
		name       string
		model      string
		count      int
		filterLast bool
		wantError  bool
	}{
		{name: "512 expanded functions are accepted", model: "gemini-4-neon", count: 512},
		{name: "513 expanded functions are rejected", model: "gemini-4-neon", count: 513, wantError: true},
		{name: "payload filter reduces the final count", model: "gemini-4-neon", count: 513, filterLast: true},
		{name: "other model families are unaffected", model: "kimi-k3", count: 513},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tools := make([]map[string]any, tc.count)
			for i := range tools {
				tools[i] = map[string]any{
					"type": "function", "name": fmt.Sprintf("read_%d", i),
					"parameters": map[string]any{"type": "object", "properties": map[string]any{}},
				}
			}
			payload, err := json.Marshal(map[string]any{
				"model": copilot.ModelPrefix + tc.model,
				"input": "hello",
				"tools": []map[string]any{{"type": "namespace", "name": "workspace", "tools": tools}},
			})
			if err != nil {
				t.Fatal(err)
			}
			cfg := &config.Config{}
			if tc.filterLast {
				cfg.Payload.Filter = []config.PayloadFilterRule{{
					Models: []config.PayloadModelRule{{Name: tc.model}},
					Params: []string{"tools.512"},
				}}
			}
			exec := NewCopilotExecutor(cfg)
			auth := copilotTestAuth(t, "account", tc.model, copilot.Chat)
			for _, stream := range []bool{false, true} {
				prepared, errPrepare := exec.prepare(t.Context(), auth,
					cliproxyexecutor.Request{Model: copilot.ModelPrefix + tc.model, Payload: payload},
					cliproxyexecutor.Options{SourceFormat: tr.FormatOpenAIResponse}, stream, false)
				if tc.wantError {
					status, ok := errPrepare.(interface{ StatusCode() int })
					if !ok || status.StatusCode() != http.StatusBadRequest {
						t.Fatalf("stream=%t: expected HTTP 400, got %v", stream, errPrepare)
					}
					for _, detail := range []string{"513", "512", "after translation", "code_mode_only"} {
						if !strings.Contains(errPrepare.Error(), detail) {
							t.Errorf("missing diagnostic %q: %v", detail, errPrepare)
						}
					}
					continue
				}
				if errPrepare != nil {
					t.Fatalf("stream=%t: %v", stream, errPrepare)
				}
				want := tc.count
				if tc.filterLast {
					want--
				}
				if got := len(ojson.GetBytesNoCopy(prepared.body, "tools").Array()); got != want {
					t.Errorf("stream=%t: got %d tools, want %d", stream, got, want)
				}
			}
		})
	}
}
