package auth

// GeminiNativeActionSupport optionally reports whether an executor can dispatch native
// Gemini actions (embedContent, batchEmbedContents, decisions). It does not change
// ProviderExecutor or the plugin ABI.
type GeminiNativeActionSupport interface {
	SupportsGeminiNativeAction() bool
}

// SupportsGeminiNativeActionForProviders requires native action support from every
// routing candidate. Providers without an executor are unsupported.
func (m *Manager) SupportsGeminiNativeActionForProviders(providers []string) bool {
	if m == nil || len(providers) == 0 {
		return false
	}
	for _, provider := range providers {
		executor, okExecutor := m.Executor(provider)
		if !okExecutor || executor == nil {
			return false
		}
		support, okSupport := unwrapProviderExecutor(executor).(GeminiNativeActionSupport)
		if !okSupport || !support.SupportsGeminiNativeAction() {
			return false
		}
	}
	return true
}
