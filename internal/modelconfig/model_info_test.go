package modelconfig

import (
	"reflect"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/thinking/provider/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/modelcatalog/metadata"
)

func TestResolveModelInfoUsesSuffixFreeStaticCapabilities(t *testing.T) {
	info := ResolveModelInfo("claude-opus-4-6(high)", "claude", nil)
	if info == nil || info.Thinking == nil {
		t.Fatalf("ResolveModelInfo() = %+v, want inherited thinking support", info)
	}
	if info.ID != "claude-opus-4-6(high)" {
		t.Fatalf("model ID = %q, want configured upstream name", info.ID)
	}
	if info.UserDefined {
		t.Fatal("resolved capability snapshot must not be user-defined")
	}
}

func TestResolveModelInfoAnthropicQualifiedClaude(t *testing.T) {
	// Use a known dated variant as well as models that may not be in the catalog yet.
	for _, id := range []string{"claude-sonnet-5-5-20261001[1m](high)", "claude-opus-5-6", "claude-sonnet-5-6"} {
		name := "anthropic/" + id
		got := ResolveModelInfo(name, "claude", nil)
		want := ResolveModelInfo(id, "claude", nil)
		if got.ID != name || !reflect.DeepEqual(got.Thinking, want.Thinking) {
			t.Errorf("resolved %q as %q with thinking %+v, want original ID and %+v", name, got.ID, got.Thinking, want.Thinking)
		}
	}

	const name = "anthropic/claude-sonnet-5-5[1m]"
	configured := &registry.ThinkingSupport{Levels: []string{"high"}}
	if got := ResolveModelInfo(name, "claude", configured).Thinking; got == nil || !reflect.DeepEqual(got.Levels, configured.Levels) {
		t.Fatalf("explicit thinking levels lost: %+v", got)
	}
	if got := ResolveModelInfo(name, "openai-compatibility", nil); got.Thinking != nil {
		t.Errorf("unrelated provider inherited Claude thinking: %+v", got.Thinking)
	}
	if got := ResolveModelInfo("other/claude-sonnet-5-5[1m]", "claude", nil); got.Thinking != nil {
		t.Errorf("unrelated namespace inherited Claude thinking: %+v", got.Thinking)
	}
}

func TestResolveModelInfoDecisionsUsesProviderCatalog(t *testing.T) {
	for _, tc := range []struct {
		provider string
		want     bool
	}{{"copilot", true}, {"openai-compatibility", false}, {"codex", false}} {
		info := ResolveModelInfo("gpt-6-luna-decisions(high)", tc.provider, nil)
		if info.SupportsDecisions != tc.want {
			t.Errorf("%s supports_decisions = %t, want %t", tc.provider, info.SupportsDecisions, tc.want)
		}
	}
}

func TestCodexEffortUpdatesStayOnCodexRoutes(t *testing.T) {
	const model = "gpt-6.3-astra"
	for _, tc := range []struct {
		provider string
		want     bool
	}{{"codex", true}, {"openai-compatibility", false}, {"xai", false}} {
		t.Run(tc.provider, func(t *testing.T) {
			for _, info := range []*registry.ModelInfo{
				ResolveModelInfo(model+"(max)", tc.provider, nil),
				registry.LookupModelInfo(model, tc.provider),
			} {
				if info == nil || info.Thinking == nil || info.SupportConfigurationUpdate != tc.want {
					t.Errorf("model = %+v, want thinking with configuration_update=%t", info, tc.want)
				}
			}
		})
	}
}

func TestResolveModelInfoExplicitThinkingOverridesAndClones(t *testing.T) {
	support := &registry.ThinkingSupport{Levels: []string{" XHIGH ", "xhigh", " High "}, Modes: []string{" Persistent ", "persistent"}}
	info := ResolveModelInfo("custom-model", "codex", support)
	if info == nil || info.Thinking == nil {
		t.Fatalf("ResolveModelInfo() = %+v, want explicit thinking support", info)
	}
	if got := info.Thinking.Levels; len(got) != 2 || got[0] != "xhigh" || got[1] != "high" {
		t.Fatalf("normalized levels = %v, want [xhigh high]", got)
	}
	support.Levels[0] = "low"
	support.Modes[0] = "ultra"
	if got := info.Thinking.Modes; len(got) != 1 || got[0] != "persistent" {
		t.Fatalf("normalized modes = %v, want [persistent]", got)
	}
	if info.Thinking.Levels[0] != "xhigh" {
		t.Fatal("resolved thinking support shares mutable config storage")
	}
}

func TestNormalizeThinkingSupportDerivesSpecialLevelFlags(t *testing.T) {
	support := metadata.NormalizeThinkingSupport(&registry.ThinkingSupport{Levels: []string{"low", "none", "auto"}})
	if support == nil {
		t.Fatal("NormalizeThinkingSupport() = nil")
	}
	if !support.ZeroAllowed {
		t.Fatal("none level did not enable ZeroAllowed")
	}
	if !support.DynamicAllowed {
		t.Fatal("auto level did not enable DynamicAllowed")
	}
}

// A claude-api-key model entry with its own thinking levels must keep the catalog
// way of turning thinking off: claude-sonnet-5-5 rejects "disabled".
func TestResolveModelInfoConfiguredThinkingKeepsCatalogDisableType(t *testing.T) {
	configured := &registry.ThinkingSupport{Levels: []string{"low", "medium", "high", "none"}}
	info := ResolveModelInfo("claude-sonnet-5-5", "claude", configured)
	if info == nil || info.Thinking == nil {
		t.Fatalf("ResolveModelInfo() = %+v, want thinking support", info)
	}
	if got := info.Thinking.DisableType; got != "between_tools" {
		t.Fatalf("DisableType = %q, want catalog between_tools", got)
	}
	if got := info.Thinking.Levels; len(got) != 4 || got[3] != "none" {
		t.Fatalf("levels = %v, want configured [low medium high none]", got)
	}

	body := []byte(`{"model":"claude-sonnet-5-5","messages":[{"role":"user","content":"hi"}],"thinking":{"type":"disabled"}}`)
	out, err := thinking.ApplyThinkingWithModelInfo(body, nil, "claude-sonnet-5-5", "claude", "claude", "claude", info)
	if err != nil {
		t.Fatalf("ApplyThinkingWithModelInfo: %v", err)
	}
	if got := ojson.GetBytesNoCopy(out, "thinking").Raw; got != `{"type":"between_tools"}` {
		t.Fatalf("thinking = %s, want {\"type\":\"between_tools\"}; body=%s", got, out)
	}

	explicit := ResolveModelInfo("claude-sonnet-5-5", "claude", &registry.ThinkingSupport{Levels: []string{"low"}, DisableType: "disabled"})
	if got := explicit.Thinking.DisableType; got != "disabled" {
		t.Fatalf("explicit DisableType = %q, want configured disabled", got)
	}
	if other := ResolveModelInfo("claude-opus-5", "claude", configured); other.Thinking.DisableType != "" {
		t.Fatalf("claude-opus-5 DisableType = %q, want empty", other.Thinking.DisableType)
	}
	if variant := ResolveModelInfo("claude-sonnet-5-5[1m]", "claude", configured); variant.Thinking.DisableType != "between_tools" {
		t.Fatalf("claude-sonnet-5-5[1m] DisableType = %q, want catalog between_tools", variant.Thinking.DisableType)
	}
}

func TestResolveModelInfoUnknownModelKeepsMissingCapability(t *testing.T) {
	info := ResolveModelInfo("unknown-configured-model", "claude", nil)
	if info == nil {
		t.Fatal("ResolveModelInfo() = nil")
	}
	if info.Thinking != nil {
		t.Fatalf("unknown model thinking = %+v, want nil", info.Thinking)
	}
	if info.UserDefined {
		t.Fatal("unknown configured model must use its exact bound capability")
	}
}

func TestResolveModelInfoOpenRouterVariantsInheritCatalog(t *testing.T) {
	wantLevels := []string{"minimal", "low", "medium", "high", "xhigh", "max"}
	for _, id := range []string{
		"meta/muse-ember-1.1:free",
		"meta/muse-ember-1.1.free",
		"meta/muse-ember-1.1",
		"muse-ember-1.1",
		"meta/muse-ember-1.1:free(high)",
	} {
		info := ResolveModelInfo(id, "openai-compatibility", nil)
		if info == nil || info.Thinking == nil {
			t.Fatalf("%q: ResolveModelInfo() = %+v, want inherited thinking support", id, info)
		}
		if got := info.Thinking.Levels; len(got) != len(wantLevels) {
			t.Fatalf("%q: levels = %v, want %v", id, got, wantLevels)
		} else {
			for i, want := range wantLevels {
				if got[i] != want {
					t.Fatalf("%q: levels = %v, want %v", id, got, wantLevels)
				}
			}
		}
		if info.ID != id {
			t.Fatalf("%q: model ID = %q, want configured upstream name", id, info.ID)
		}
		if info.ContextLength != 1048576 || info.MaxCompletionTokens != 524288 {
			t.Fatalf("%q: context/output = %d/%d, want 1048576/524288", id, info.ContextLength, info.MaxCompletionTokens)
		}
	}
	// Other OpenRouter variants inherit their own catalog levels.
	spark := ResolveModelInfo("meta/muse-spark-1.1:free", "openai-compatibility", nil)
	if spark == nil || spark.Thinking == nil || len(spark.Thinking.Levels) != 4 || spark.Thinking.Levels[3] != "xhigh" {
		t.Fatalf("muse-spark-1.1:free = %+v, want [low medium high xhigh]", spark)
	}
	// Unknown models still resolve to no capability here; the compat default
	// is applied by the caller.
	unknown := ResolveModelInfo("meta/unknown-model-9:free", "openai-compatibility", nil)
	if unknown == nil || unknown.Thinking != nil {
		t.Fatalf("unknown variant = %+v, want nil thinking", unknown)
	}
	if unknown.ContextLength != 0 {
		t.Fatalf("unknown variant context = %d, want 0", unknown.ContextLength)
	}
}
