package claude

import (
	. "github.com/gemmux/cpa-translator/internal/constant"
	"github.com/gemmux/cpa-translator/internal/interfaces"
	"github.com/gemmux/cpa-translator/internal/translator/translator"
)

func init() {
	translator.Register(
		Claude,
		Interactions,
		ConvertClaudeRequestToInteractions,
		interfaces.TranslateResponse{
			Stream:     ConvertInteractionsResponseToClaude,
			NonStream:  ConvertInteractionsResponseToClaudeNonStream,
			TokenCount: ClaudeTokenCount,
		},
	)
}
