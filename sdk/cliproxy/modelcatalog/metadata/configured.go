// Package metadata exposes model definitions and rules shared by catalog hosts.
package metadata

import (
	"slices"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
)

// ModelInfo describes a configured or published model.
type ModelInfo = registry.ModelInfo

// NativeCapabilities preserves explicit false values separately from unknown support.
type NativeCapabilities = registry.NativeCapabilities

// ThinkingSupport describes the model's reasoning controls.
type ThinkingSupport = registry.ThinkingSupport

// ApplyConfiguredCapabilities resolves a native model name, not its published alias.
// The host supplies its channel-specific catalog. Decisions must be confirmed by
// that catalog; explicit modalities, generation methods and native flags win.
func ApplyConfiguredCapabilities(dst *ModelInfo, name, channel string, lookup func(name, channel string) *ModelInfo) {
	if dst == nil || lookup == nil {
		return
	}
	name = strings.TrimSpace(name)
	if base := strings.TrimSpace(thinking.ParseSuffix(name).ModelName); base != "" {
		name = base
	}
	preset := lookup(name, channel)
	dst.SupportsDecisions = preset != nil && preset.SupportsDecisions
	if preset == nil {
		return
	}
	if src := preset.NativeCapabilities; src != nil {
		var caps NativeCapabilities
		if dst.NativeCapabilities != nil {
			caps = *dst.NativeCapabilities
		}
		if caps.WebSearch == nil && src.WebSearch != nil {
			value := *src.WebSearch
			caps.WebSearch = &value
		}
		if caps.ToolSearch == nil && src.ToolSearch != nil {
			value := *src.ToolSearch
			caps.ToolSearch = &value
		}
		dst.NativeCapabilities = &caps
	}
	if len(dst.SupportedInputModalities) == 0 {
		dst.SupportedInputModalities = slices.Clone(preset.SupportedInputModalities)
	}
	if len(dst.SupportedOutputModalities) == 0 {
		dst.SupportedOutputModalities = slices.Clone(preset.SupportedOutputModalities)
	}
	if len(dst.SupportedGenerationMethods) == 0 {
		dst.SupportedGenerationMethods = slices.Clone(preset.SupportedGenerationMethods)
	}
}
