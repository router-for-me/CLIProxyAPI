package auth

import (
	"fmt"
	"net/http"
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

// geminiNativeActionUnsupportedError is the shared rejection for native Gemini
// actions that reach an executor without native dispatch support.
func geminiNativeActionUnsupportedError(action, provider string) *Error {
	provider = strings.TrimSpace(provider)
	if provider == "" {
		provider = "unknown"
	}
	return &Error{
		Code:       "native_action_unsupported",
		Message:    fmt.Sprintf("native gemini action %q is not supported by provider %s", action, provider),
		HTTPStatus: http.StatusBadRequest,
	}
}

// FilterGeminiNativeActionProviders keeps only providers whose executor can dispatch
// native Gemini actions. The "home" route is preserved because Home resolves its
// executor at dispatch time and validates native action support there.
func (m *Manager) FilterGeminiNativeActionProviders(providers []string) []string {
	if len(providers) == 0 {
		return nil
	}
	filtered := make([]string, 0, len(providers))
	for _, provider := range providers {
		trimmed := strings.TrimSpace(provider)
		if strings.EqualFold(trimmed, "home") || (m != nil && m.SupportsGeminiNativeActionForProviders([]string{trimmed})) {
			filtered = append(filtered, provider)
		}
	}
	return filtered
}
