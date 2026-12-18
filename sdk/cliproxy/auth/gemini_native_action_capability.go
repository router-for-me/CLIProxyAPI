package auth

import (
	"strings"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// GeminiNativeActionSupport optionally reports whether an executor can dispatch native
// Gemini actions (embedContent, batchEmbedContents, decisions). It does not change
// ProviderExecutor or the plugin ABI.
type GeminiNativeActionSupport interface {
	SupportsGeminiNativeAction() bool
}

// GeminiNativeActionFromRequest returns the native Gemini model action carried by request
// metadata, or an empty string for ordinary chat requests.
func GeminiNativeActionFromRequest(req cliproxyexecutor.Request) string {
	return geminiNativeActionFromMetadata(req.Metadata)
}

func geminiNativeActionFromMetadata(metadata map[string]any) string {
	if metadata == nil {
		return ""
	}
	action, _ := metadata[cliproxyexecutor.RequestActionMetadataKey].(string)
	action = strings.TrimSpace(action)
	switch action {
	case "embedContent", "batchEmbedContents", "decisions":
		return action
	default:
		return ""
	}
}

func executorSupportsGeminiNativeAction(executor ProviderExecutor) bool {
	if executor == nil {
		return false
	}
	support, okSupport := unwrapProviderExecutor(executor).(GeminiNativeActionSupport)
	return okSupport && support != nil && support.SupportsGeminiNativeAction()
}

// SupportsGeminiNativeActionForProviders requires native action support from every
// routing candidate. Providers without an executor are unsupported.
func (m *Manager) SupportsGeminiNativeActionForProviders(providers []string) bool {
	if m == nil || len(providers) == 0 {
		return false
	}
	for _, provider := range providers {
		executor, okExecutor := m.Executor(provider)
		if !okExecutor || !executorSupportsGeminiNativeAction(executor) {
			return false
		}
	}
	return true
}
