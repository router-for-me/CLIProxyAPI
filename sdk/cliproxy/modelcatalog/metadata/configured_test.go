package metadata_test

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/modelcatalog/metadata"
)

func TestApplyConfiguredCapabilities(t *testing.T) {
	yes, no := true, false
	preset := &metadata.ModelInfo{
		SupportsDecisions: true, NativeCapabilities: &metadata.NativeCapabilities{WebSearch: &yes, ToolSearch: &yes},
		SupportedInputModalities: []string{"IMAGE"}, SupportedOutputModalities: []string{"TEXT"},
		SupportedGenerationMethods: []string{"generate"},
	}
	lookup := func(name, channel string) *metadata.ModelInfo {
		if name == "native" && channel == "codex" {
			return preset
		}
		return nil
	}
	dst := &metadata.ModelInfo{ID: "alias", SupportedInputModalities: []string{"TEXT"},
		NativeCapabilities: &metadata.NativeCapabilities{WebSearch: &no}}
	metadata.ApplyConfiguredCapabilities(dst, " native(high) ", "codex", lookup)
	if !dst.SupportsDecisions || *dst.NativeCapabilities.WebSearch || !*dst.NativeCapabilities.ToolSearch ||
		dst.ID != "alias" || dst.SupportedInputModalities[0] != "TEXT" || dst.SupportedOutputModalities[0] != "TEXT" ||
		dst.SupportedGenerationMethods[0] != "generate" {
		t.Fatalf("incorrect merged capabilities: %+v", dst)
	}
	*dst.NativeCapabilities.ToolSearch = false
	dst.SupportedOutputModalities[0], dst.SupportedGenerationMethods[0] = "other", "other"
	if !yes || preset.SupportedOutputModalities[0] != "TEXT" || preset.SupportedGenerationMethods[0] != "generate" {
		t.Fatal("model inherited mutable catalog storage")
	}
	missing := &metadata.ModelInfo{SupportsDecisions: true}
	metadata.ApplyConfiguredCapabilities(missing, "native", "claude", lookup)
	if missing.SupportsDecisions || missing.NativeCapabilities != nil {
		t.Fatal("missing channel inherited capabilities")
	}
}
