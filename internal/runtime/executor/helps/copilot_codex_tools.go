package helps

import (
	"bytes"
	"context"

	"github.com/MoeForge/moego/ojson"
	multiagentv2 "github.com/router-for-me/CLIProxyAPI/v8/internal/client/codex/optimize-multi-agent-v2"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// RestoreCopilotNativeCollaborationTools restores only boundary-prepared tools
// for the selected native OpenAI Responses route. Other Copilot models retain
// plaintext preparation. Restore before history capture, translation and user
// payload configuration so retries do not modify shared input or override rules.
func RestoreCopilotNativeCollaborationTools(ctx context.Context, from, to translator.Format, model string, original, working []byte) ([]byte, []byte) {
	if to != translator.FormatOpenAIResponse ||
		(from != translator.FormatOpenAIResponse && from != translator.FormatCodex) ||
		!isCopilotOpenAIModel(model) || !multiagentv2.HasPreparedCodexMultiAgentV2Tools(ctx) {
		return original, working
	}
	restore := func(body []byte) []byte {
		doc := ojson.NewDoc(body)
		if !multiagentv2.RestorePreparedCodexMultiAgentV2ToolsDoc(doc, ctx) {
			return body
		}
		return doc.Bytes()
	}
	restoredOriginal := restore(original)
	if bytes.Equal(original, working) {
		return restoredOriginal, restoredOriginal
	}
	return restoredOriginal, restore(working)
}
