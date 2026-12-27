package responses

import (
	. "github.com/gemmux/cpa-translator/internal/constant"
	"github.com/gemmux/cpa-translator/internal/interfaces"
	"github.com/gemmux/cpa-translator/internal/translator/translator"
)

func init() {
	translator.Register(
		OpenaiResponse,
		Gemini,
		ConvertOpenAIResponsesRequestToGemini,
		interfaces.TranslateResponse{
			Stream:    ConvertGeminiResponseToOpenAIResponses,
			NonStream: ConvertGeminiResponseToOpenAIResponsesNonStream,
		},
	)
}
