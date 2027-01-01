package helps

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	multiagentv2 "github.com/router-for-me/CLIProxyAPI/v8/internal/client/codex/optimize-multi-agent-v2"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestRestoreCopilotNativeCollaborationToolsFollowsSelectedRoute(t *testing.T) {
	const path = "tools.0.tools.0.parameters.properties.message.encrypted"
	for _, tc := range []struct {
		name, model string
		from, to    translator.Format
		restore     bool
	}{
		{"native GPT", "gpt-6.1-sol", translator.FormatOpenAIResponse, translator.FormatOpenAIResponse, true},
		{"qualified GPT", "copilot/gpt-6.1-sol", translator.FormatOpenAIResponse, translator.FormatOpenAIResponse, true},
		{"Codex wire", "gpt-6.1-sol", translator.FormatCodex, translator.FormatOpenAIResponse, true},
		{"MAI Responses", "mai-code-2", translator.FormatOpenAIResponse, translator.FormatOpenAIResponse, false},
		{"Grok Responses", "grok-4.7", translator.FormatOpenAIResponse, translator.FormatOpenAIResponse, false},
		{"Chat target", "gpt-6.1-sol", translator.FormatOpenAIResponse, translator.FormatOpenAI, false},
		{"Chat source", "gpt-6.1-sol", translator.FormatOpenAI, translator.FormatOpenAIResponse, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			c.Request.Header.Set("User-Agent", "codex_cli_rs/0.180.0-alpha.5.1")
			ctx := context.WithValue(t.Context(), "gin", c)
			doc := ojson.NewDocString(`{"tools":[{"type":"namespace","name":"collaboration","tools":[{"type":"function","name":"followup_task","parameters":{"properties":{"message":{"type":"string","encrypted":true}}}}]}]}`)
			multiagentv2.PrepareCodexMultiAgentV2ToolsDoc(doc, ctx, c.Request.Header, true, false)
			original := doc.Bytes()
			// Interceptors can edit the envelope independently of tool definitions.
			workingDoc := ojson.NewDoc(original)
			_ = workingDoc.Set("tool_choice", "none")
			working := workingDoc.Bytes()
			restoredOriginal, restoredWorking := RestoreCopilotNativeCollaborationTools(ctx, tc.from, tc.to, tc.model, original, working)
			for _, body := range [][]byte{restoredOriginal, restoredWorking} {
				if got := ojson.GetBytesNoCopy(body, path).Type == ojson.True; got != tc.restore {
					t.Fatalf("encryption restored = %t, want %t", got, tc.restore)
				}
			}
			if ojson.GetBytesNoCopy(restoredWorking, "tool_choice").String() != "none" {
				t.Fatal("restoration lost the working envelope")
			}
			if ojson.GetBytesNoCopy(original, path).Exists() || ojson.GetBytesNoCopy(working, path).Exists() {
				t.Fatal("restoration modified bytes shared with another attempt")
			}
		})
	}
}
