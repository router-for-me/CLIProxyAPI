package responses

import (
	. "github.com/router-for-me/CLIProxyAPI/v8/internal/constant"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func init() {
	sdktranslator.Default().RegisterModelOnlyResponse(
		sdktranslator.FromString(OpenaiResponse),
		sdktranslator.FromString(Codex),
		ConvertOpenAIResponsesRequestToCodex,
		interfaces.TranslateResponse{
			Stream:    ConvertCodexResponseToOpenAIResponses,
			NonStream: ConvertCodexResponseToOpenAIResponsesNonStream,
		},
	)
	sdktranslator.RegisterRequestDoc(
		sdktranslator.FromString(OpenaiResponse),
		sdktranslator.FromString(Codex),
		ConvertOpenAIResponsesRequestToCodexDoc,
	)
}
