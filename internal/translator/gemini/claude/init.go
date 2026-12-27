package claude

import (
	. "github.com/gemmux/cpa-translator/internal/constant"
	"github.com/gemmux/cpa-translator/internal/interfaces"
	"github.com/gemmux/cpa-translator/internal/translator/translator"
)

func init() {
	translator.Register(
		Claude,
		Gemini,
		ConvertClaudeRequestToGemini,
		interfaces.TranslateResponse{
			Stream:     ConvertGeminiResponseToClaude,
			NonStream:  ConvertGeminiResponseToClaudeNonStream,
			TokenCount: ClaudeTokenCount,
		},
	)
}
