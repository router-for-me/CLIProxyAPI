package translator

import (
	_ "github.com/gemmux/cpa-translator/internal/translator/gemini/claude"
	_ "github.com/gemmux/cpa-translator/internal/translator/gemini/gemini"
	_ "github.com/gemmux/cpa-translator/internal/translator/gemini/interactions"
	_ "github.com/gemmux/cpa-translator/internal/translator/gemini/openai/chat-completions"
	_ "github.com/gemmux/cpa-translator/internal/translator/gemini/openai/responses"
	_ "github.com/gemmux/cpa-translator/internal/translator/interactions/claude"
	_ "github.com/gemmux/cpa-translator/internal/translator/openai/interactions/chat-completions"
	_ "github.com/gemmux/cpa-translator/internal/translator/openai/interactions/responses"
)
