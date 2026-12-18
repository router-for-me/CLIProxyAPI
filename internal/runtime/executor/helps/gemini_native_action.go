package helps

import (
	"fmt"
	"strings"

	"github.com/MoeForge/moego/ojson"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// GeminiNativeAction returns the native (non-chat) Gemini model action carried by request
// metadata, or an empty string when the request is an ordinary chat request.
func GeminiNativeAction(req cliproxyexecutor.Request) string {
	if action := GeminiEmbeddingAction(req); action != "" {
		return action
	}
	return GeminiDecisionAction(req)
}

// IsGeminiNativeAction reports whether action is a supported native (non-chat) Gemini action.
func IsGeminiNativeAction(action string) bool {
	return IsGeminiEmbeddingAction(action) || IsGeminiDecisionsAction(action)
}

// PrepareGeminiNativeActionDoc builds the native upstream payload for a non-chat Gemini
// action. Native payloads must never be normalized as chat requests, so callers that
// share a chat-oriented preparation path must use this dispatcher instead.
func PrepareGeminiNativeActionDoc(payload []byte, baseModel, action string) (*ojson.Doc, error) {
	switch strings.TrimSpace(action) {
	case GeminiEmbedContentAction, GeminiBatchEmbedContentsAction:
		return PrepareGeminiEmbeddingDoc(payload, baseModel, action)
	case GeminiDecisionsAction:
		return PrepareGeminiDecisionsDoc(payload, baseModel)
	default:
		return nil, fmt.Errorf("unsupported native gemini action %q", action)
	}
}
