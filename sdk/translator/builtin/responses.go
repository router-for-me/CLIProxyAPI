package builtin

import (
	"context"

	"github.com/MoeForge/moego/ojson"
	codexclaude "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/codex/claude"
	codexchat "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/codex/openai/chat-completions"
	translatorcommon "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// NewResponsesRegistry returns translators to the standard OpenAI Responses
// API, without Codex defaults.
//
// The returned registry is independent of builtin.Registry() and registers
// Claude Messages and OpenAI Chat Completions request/response translators for
// FormatOpenAIResponse without modifying global registrations.
func NewResponsesRegistry() *sdktranslator.Registry {
	r := sdktranslator.NewRegistry()
	for _, pair := range []struct {
		source     sdktranslator.Format
		request    sdktranslator.RequestTransform
		stream     sdktranslator.ResponseStreamTransform
		nonStream  sdktranslator.ResponseNonStreamTransform
		tokenCount sdktranslator.ResponseTokenCountTransform
	}{
		{
			source:    sdktranslator.FormatOpenAI,
			request:   codexchat.ConvertOpenAIRequestToResponses,
			stream:    codexchat.ConvertCodexResponseToOpenAI,
			nonStream: codexchat.ConvertCodexResponseToOpenAINonStream,
		},
		{
			source:     sdktranslator.FormatClaude,
			request:    codexclaude.ConvertClaudeRequestToResponses,
			stream:     codexclaude.ConvertCodexResponseToClaude,
			nonStream:  codexclaude.ConvertCodexResponseToClaudeNonStream,
			tokenCount: codexclaude.ClaudeTokenCount,
		},
	} {
		r.Register(
			pair.source,
			sdktranslator.FormatOpenAIResponse,
			pair.request,
			sdktranslator.ResponseTransform{
				Stream: pair.stream,
				NonStream: func(ctx context.Context, model string, original, request, response []byte, state *any) []byte {
					return pair.nonStream(ctx, model, original, request, normalizeResponsesNonStream(response), state)
				},
				TokenCount: pair.tokenCount,
			},
		)
	}
	return r
}

func normalizeResponsesNonStream(response []byte) []byte {
	if ojson.GetBytesNoCopy(response, "type").String() != "" {
		return response
	}
	return translatorcommon.WrapResponsesTerminalEvent(response)
}
