package auth

import (
	"strings"

	"github.com/MoeForge/moego/ojson"
)

// ResponsesCompactionReplaySupport is an optional executor capability. It keeps
// transport gates aligned with the executor and selected credential without
// extending the mandatory ProviderExecutor interface.
type ResponsesCompactionReplaySupport interface {
	SupportsResponsesCompactionReplay(auth *Auth) bool
}

// SupportsResponsesCompactionReplay resolves wrappers and the selected executor.
// The legacy Codex default is retained for hosts that have not registered an
// executor or that use older wrappers without this optional capability.
func SupportsResponsesCompactionReplay(executor ProviderExecutor, auth *Auth) bool {
	if auth == nil {
		return false
	}
	if capable, ok := executor.(ResponsesCompactionReplaySupport); ok {
		return capable.SupportsResponsesCompactionReplay(auth)
	}
	if owned := unwrapProviderExecutor(executor); owned != nil {
		if capable, ok := owned.(ResponsesCompactionReplaySupport); ok {
			return capable.SupportsResponsesCompactionReplay(auth)
		}
	}
	return strings.EqualFold(strings.TrimSpace(auth.Provider), "codex")
}

// SupportsResponsesCompactionReplay queries the current executor registry, so
// reloading or replacing an executor does not leave stale transport capability.
func (m *Manager) SupportsResponsesCompactionReplay(auth *Auth) bool {
	if m == nil || auth == nil {
		return false
	}
	m.mu.RLock()
	executor := m.executors[strings.ToLower(strings.TrimSpace(executorKeyFromAuth(auth)))]
	m.mu.RUnlock()
	return SupportsResponsesCompactionReplay(executor, auth)
}

// ResponsesCompactionReplayFormats identifies the formats required by a transcript.
type ResponsesCompactionReplayFormats uint8

const (
	ResponsesCompactionReplayCPA ResponsesCompactionReplayFormats = 1 << iota
	ResponsesCompactionReplayNative
)

// These prefixes identify core CPA capsules; recognition does not validate their contents.
const (
	ResponsesCompactionCapsulePrefix = "cpa-ag-compact-v1:"
	ResponsesCompactionItemIDPrefix  = "cmp_ag_compact_"
)

// Supports requires every requested format, rather than just one compatible item.
func (supported ResponsesCompactionReplayFormats) Supports(required ResponsesCompactionReplayFormats) bool {
	return required != 0 && required & ^supported == 0
}

// RecognizedCPAResponsesCompactionCapsule recognizes the core capsule envelope.
func RecognizedCPAResponsesCompactionCapsule(content string) bool {
	return strings.HasPrefix(strings.TrimSpace(content), ResponsesCompactionCapsulePrefix)
}

// RecognizedCPAResponsesCompactionItem shares core recognition with executor expansion.
func RecognizedCPAResponsesCompactionItem(item ojson.Result) bool {
	return item.Get("type").String() == "compaction" &&
		(RecognizedCPAResponsesCompactionCapsule(item.Get("encrypted_content").String()) ||
			strings.HasPrefix(strings.TrimSpace(item.Get("id").String()), ResponsesCompactionItemIDPrefix))
}

// ResponsesCompactionReplayFormatsForInput classifies all compaction markers.
// Native here means a non-core format, including opaque plugin capsules.
func ResponsesCompactionReplayFormatsForInput(input ojson.Result) ResponsesCompactionReplayFormats {
	var formats ResponsesCompactionReplayFormats
	for _, item := range input.Array() {
		switch item.Get("type").String() {
		case "compaction":
			if RecognizedCPAResponsesCompactionItem(item) {
				formats |= ResponsesCompactionReplayCPA
			} else {
				formats |= ResponsesCompactionReplayNative
			}
		case "compaction_summary":
			formats |= ResponsesCompactionReplayNative
		}
	}
	return formats
}

// ResponsesCompactionReplayFormatSupport refines the legacy any-replay capability.
// Executors with partial format support should implement this optional interface.
type ResponsesCompactionReplayFormatSupport interface {
	SupportsResponsesCompactionReplayFormats(auth *Auth, formats ResponsesCompactionReplayFormats) bool
}

// SupportsResponsesCompactionReplayFormats resolves the selected executor and wrappers.
// Older executors retain their existing replay contract; partial support is explicit.
func SupportsResponsesCompactionReplayFormats(executor ProviderExecutor, auth *Auth, formats ResponsesCompactionReplayFormats) bool {
	if auth == nil || !(ResponsesCompactionReplayCPA | ResponsesCompactionReplayNative).Supports(formats) {
		return false
	}
	if capable, ok := executor.(ResponsesCompactionReplayFormatSupport); ok {
		return capable.SupportsResponsesCompactionReplayFormats(auth, formats)
	}
	if capable, ok := executor.(ResponsesCompactionReplaySupport); ok && !capable.SupportsResponsesCompactionReplay(auth) {
		return false
	}
	if owned := unwrapProviderExecutor(executor); owned != nil {
		if capable, ok := owned.(ResponsesCompactionReplayFormatSupport); ok {
			return capable.SupportsResponsesCompactionReplayFormats(auth, formats)
		}
	}
	return SupportsResponsesCompactionReplay(executor, auth)
}

// SupportsResponsesCompactionReplayFormats queries the current executor registry.
func (m *Manager) SupportsResponsesCompactionReplayFormats(auth *Auth, formats ResponsesCompactionReplayFormats) bool {
	if m == nil || auth == nil {
		return false
	}
	m.mu.RLock()
	executor := m.executors[strings.ToLower(strings.TrimSpace(executorKeyFromAuth(auth)))]
	m.mu.RUnlock()
	return SupportsResponsesCompactionReplayFormats(executor, auth, formats)
}
