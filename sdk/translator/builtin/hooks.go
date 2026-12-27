package builtin

import (
	oiresponses "github.com/gemmux/cpa-translator/internal/translator/openai/interactions/responses"
)

// SetExternalPreviousResponseResolver wires GemMux's persistent affinity store
// into CLIProxyAPI's OpenAI Responses <-> Google Interactions translator.
func SetExternalPreviousResponseResolver(fn func(id string) (string, bool)) {
	oiresponses.SetExternalPreviousResponseResolver(fn)
}
