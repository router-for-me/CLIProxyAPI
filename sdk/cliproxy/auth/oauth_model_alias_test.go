package auth

import (
	"testing"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestResolveOAuthUpstreamModel_SuffixPreservation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		aliases map[string][]internalconfig.OAuthModelAlias
		channel string
		input   string
		want    string
	}{
		{
			name: "numeric suffix preserved",
			aliases: map[string][]internalconfig.OAuthModelAlias{
				"antigravity": {{Name: "gemini-2.5-pro-exp-03-25", Alias: "gemini-2.5-pro"}},
			},
			channel: "antigravity",
			input:   "gemini-2.5-pro(8192)",
			want:    "gemini-2.5-pro-exp-03-25(8192)",
		},
		{
			name: "level suffix preserved",
			aliases: map[string][]internalconfig.OAuthModelAlias{
				"claude": {{Name: "claude-sonnet-4-5-20250514", Alias: "claude-sonnet-4-5"}},
			},
			channel: "claude",
			input:   "claude-sonnet-4-5(high)",
			want:    "claude-sonnet-4-5-20250514(high)",
		},
		{
			name: "no suffix unchanged",
			aliases: map[string][]internalconfig.OAuthModelAlias{
				"antigravity": {{Name: "gemini-2.5-pro-exp-03-25", Alias: "gemini-2.5-pro"}},
			},
			channel: "antigravity",
			input:   "gemini-2.5-pro",
			want:    "gemini-2.5-pro-exp-03-25",
		},
		{
			name: "config suffix takes priority",
			aliases: map[string][]internalconfig.OAuthModelAlias{
				"claude": {{Name: "claude-sonnet-4-5-20250514(low)", Alias: "claude-sonnet-4-5"}},
			},
			channel: "claude",
			input:   "claude-sonnet-4-5(high)",
			want:    "claude-sonnet-4-5-20250514(low)",
		},
		{
			name: "auto suffix preserved",
			aliases: map[string][]internalconfig.OAuthModelAlias{
				"antigravity": {{Name: "gemini-2.5-pro-exp-03-25", Alias: "gemini-2.5-pro"}},
			},
			channel: "antigravity",
			input:   "gemini-2.5-pro(auto)",
			want:    "gemini-2.5-pro-exp-03-25(auto)",
		},
		{
			name: "none suffix preserved",
			aliases: map[string][]internalconfig.OAuthModelAlias{
				"antigravity": {{Name: "gemini-2.5-pro-exp-03-25", Alias: "gemini-2.5-pro"}},
			},
			channel: "antigravity",
			input:   "gemini-2.5-pro(none)",
			want:    "gemini-2.5-pro-exp-03-25(none)",
		},
		{
			name: "kimi suffix preserved",
			aliases: map[string][]internalconfig.OAuthModelAlias{
				"kimi": {{Name: "kimi-k2.5", Alias: "k2.5"}},
			},
			channel: "kimi",
			input:   "k2.5(high)",
			want:    "kimi-k2.5(high)",
		},
		{
			name: "meta suffix preserved",
			aliases: map[string][]internalconfig.OAuthModelAlias{
				"meta": {{Name: "muse-spark-1.3", Alias: "muse-latest"}},
			},
			channel: "meta",
			input:   "muse-latest(high)",
			want:    "muse-spark-1.3(high)",
		},
		{
			name: "case insensitive alias lookup with suffix",
			aliases: map[string][]internalconfig.OAuthModelAlias{
				"antigravity": {{Name: "gemini-2.5-pro-exp-03-25", Alias: "Gemini-2.5-Pro"}},
			},
			channel: "antigravity",
			input:   "gemini-2.5-pro(high)",
			want:    "gemini-2.5-pro-exp-03-25(high)",
		},
		{
			name: "no alias returns empty",
			aliases: map[string][]internalconfig.OAuthModelAlias{
				"antigravity": {{Name: "gemini-2.5-pro-exp-03-25", Alias: "gemini-2.5-pro"}},
			},
			channel: "antigravity",
			input:   "unknown-model(high)",
			want:    "",
		},
		{
			name: "wrong channel returns empty",
			aliases: map[string][]internalconfig.OAuthModelAlias{
				"antigravity": {{Name: "gemini-2.5-pro-exp-03-25", Alias: "gemini-2.5-pro"}},
			},
			channel: "claude",
			input:   "gemini-2.5-pro(high)",
			want:    "",
		},
		{
			name: "empty suffix filtered out",
			aliases: map[string][]internalconfig.OAuthModelAlias{
				"antigravity": {{Name: "gemini-2.5-pro-exp-03-25", Alias: "gemini-2.5-pro"}},
			},
			channel: "antigravity",
			input:   "gemini-2.5-pro()",
			want:    "gemini-2.5-pro-exp-03-25",
		},
		{
			name: "incomplete suffix treated as no suffix",
			aliases: map[string][]internalconfig.OAuthModelAlias{
				"antigravity": {{Name: "gemini-2.5-pro-exp-03-25", Alias: "gemini-2.5-pro(high"}},
			},
			channel: "antigravity",
			input:   "gemini-2.5-pro(high",
			want:    "gemini-2.5-pro-exp-03-25",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			mgr := NewManager(nil, nil, nil)
			mgr.SetConfig(&internalconfig.Config{})
			mgr.SetOAuthModelAlias(tt.aliases)

			auth := createAuthForChannel(tt.channel)
			got := mgr.resolveOAuthUpstreamModel(auth, tt.input)
			if got != tt.want {
				t.Errorf("resolveOAuthUpstreamModel(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func createAuthForChannel(channel string) *Auth {
	switch channel {
	case "antigravity":
		return &Auth{Provider: "antigravity", Attributes: map[string]string{"auth_kind": "oauth"}}
	case "claude":
		return &Auth{Provider: "claude", Attributes: map[string]string{"auth_kind": "oauth"}}
	case "vertex":
		return &Auth{Provider: "vertex", Attributes: map[string]string{"auth_kind": "oauth"}}
	case "codex":
		return &Auth{Provider: "codex", Attributes: map[string]string{"auth_kind": "oauth"}}
	case "aistudio":
		return &Auth{Provider: "aistudio"}
	case "kimi":
		return &Auth{Provider: "kimi"}
	case "meta":
		return &Auth{Provider: "meta", Attributes: map[string]string{"auth_kind": "oauth"}}
	default:
		return &Auth{Provider: channel}
	}
}

func TestOAuthModelAliasChannel_APIKeyOnlyProviderUnsupported(t *testing.T) {
	t.Parallel()

	if got := OAuthModelAliasChannel("gemini", "oauth"); got != "" {
		t.Fatalf("OAuthModelAliasChannel() = %q, want empty channel for API-key-only provider", got)
	}
}

func TestOAuthModelAliasChannel_Kimi(t *testing.T) {
	t.Parallel()

	for _, provider := range []string{"kimi", "kimi-ai", "kimi.ai", "kimi.com"} {
		if got := OAuthModelAliasChannel(provider, "oauth"); got != provider {
			t.Fatalf("OAuthModelAliasChannel(%q) = %q, want %q", provider, got, provider)
		}
	}
}

func TestOAuthModelAliasChannel_Meta(t *testing.T) {
	t.Parallel()

	if got := OAuthModelAliasChannel("meta", "oauth"); got != "meta" {
		t.Fatalf("OAuthModelAliasChannel() = %q, want %q", got, "meta")
	}
	if got := OAuthModelAliasChannel("meta", "api_key"); got != "" {
		t.Fatalf("OAuthModelAliasChannel() = %q, want empty channel for meta-api-key", got)
	}
}

func TestOAuthModelAliasChannel_PluginProvider(t *testing.T) {
	t.Parallel()

	if got := OAuthModelAliasChannel(" Sample-Provider ", "oauth"); got != "sample-provider" {
		t.Fatalf("OAuthModelAliasChannel() = %q, want %q", got, "sample-provider")
	}
	if got := OAuthModelAliasChannel("sample-provider", "api_key"); got != "" {
		t.Fatalf("OAuthModelAliasChannel() = %q, want empty channel for API key", got)
	}
}

func TestRouteAwareSelectionRequiredWithAndWithoutAliases(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	auth := &Auth{ID: "routing-test", Provider: "antigravity"}
	if manager.routeAwareSelectionRequired(auth, "public(high)") {
		t.Fatal("unaliased model should use the scheduler")
	}

	auth.Prefix = "project"
	if !manager.routeAwareSelectionRequired(auth, "project/public(high)") {
		t.Fatal("credential prefix should require route-aware selection")
	}
	auth.Prefix = ""

	aliases := []internalconfig.OAuthModelAlias{{Name: "upstream", Alias: "public"}}
	SetOAuthModelAliasesAttribute(auth, aliases)
	if !manager.routeAwareSelectionRequired(auth, "public(high)") {
		t.Fatal("credential alias should require route-aware selection")
	}
	auth.Attributes = nil

	manager.SetOAuthModelAlias(map[string][]internalconfig.OAuthModelAlias{"antigravity": aliases})
	if !manager.routeAwareSelectionRequired(auth, "public(high)") {
		t.Fatal("published global alias should require route-aware selection")
	}
}

func TestApplyOAuthModelAlias_SuffixPreservation(t *testing.T) {
	t.Parallel()

	aliases := map[string][]internalconfig.OAuthModelAlias{
		"antigravity": {{Name: "gemini-2.5-pro-exp-03-25", Alias: "gemini-2.5-pro"}},
	}

	mgr := NewManager(nil, nil, nil)
	mgr.SetConfig(&internalconfig.Config{})
	mgr.SetOAuthModelAlias(aliases)

	auth := &Auth{ID: "test-auth-id", Provider: "antigravity"}

	resolvedModel := mgr.applyOAuthModelAlias(auth, "gemini-2.5-pro(8192)")
	if resolvedModel != "gemini-2.5-pro-exp-03-25(8192)" {
		t.Errorf("applyOAuthModelAlias() model = %q, want %q", resolvedModel, "gemini-2.5-pro-exp-03-25(8192)")
	}
}

func TestApplyOAuthModelAlias_ForceMappingSameBasePreservesSuffix(t *testing.T) {
	t.Parallel()

	aliases := map[string][]internalconfig.OAuthModelAlias{
		"antigravity": {{
			Name:         "gemini-2.5-pro",
			Alias:        "gemini-2.5-pro(8192)",
			ForceMapping: true,
		}},
	}

	mgr := NewManager(nil, nil, nil)
	mgr.SetConfig(&internalconfig.Config{})
	mgr.SetOAuthModelAlias(aliases)

	auth := &Auth{ID: "test-auth-id", Provider: "antigravity"}

	resolvedModel := mgr.applyOAuthModelAlias(auth, "gemini-2.5-pro(8192)")
	if resolvedModel != "gemini-2.5-pro(8192)" {
		t.Errorf("applyOAuthModelAlias() model = %q, want %q", resolvedModel, "gemini-2.5-pro(8192)")
	}
}

func TestApplyOAuthModelAlias_PerAuthForceMappingSameBasePreservesSuffix(t *testing.T) {
	t.Parallel()

	mgr := NewManager(nil, nil, nil)
	mgr.SetConfig(&internalconfig.Config{})

	auth := &Auth{
		ID:       "test-auth-id",
		Provider: "antigravity",
		Attributes: map[string]string{
			"model_aliases": `[{"name":"gemini-2.5-pro","alias":"gemini-2.5-pro(8192)","force-mapping":true}]`,
		},
	}

	resolvedModel := mgr.applyOAuthModelAlias(auth, "gemini-2.5-pro(8192)")
	if resolvedModel != "gemini-2.5-pro(8192)" {
		t.Errorf("applyOAuthModelAlias() model = %q, want %q", resolvedModel, "gemini-2.5-pro(8192)")
	}
}

func TestApplyOAuthModelAlias_PerAuthOverridesGlobalAlias(t *testing.T) {
	t.Parallel()

	globalAliases := map[string][]internalconfig.OAuthModelAlias{
		"codex": {{Name: "gpt-5-global", Alias: "gpt-5.5"}},
	}

	mgr := NewManager(nil, nil, nil)
	mgr.SetConfig(&internalconfig.Config{})
	mgr.SetOAuthModelAlias(globalAliases)

	auth := &Auth{
		ID:       "codex-auth-id",
		Provider: "codex",
		Attributes: map[string]string{
			"auth_kind":     "oauth",
			"model_aliases": `[{"name":"gpt-5.3-codex-spark","alias":"gpt-5.5"}]`,
		},
	}

	resolvedModel := mgr.applyOAuthModelAlias(auth, "gpt-5.5(high)")
	if resolvedModel != "gpt-5.3-codex-spark(high)" {
		t.Errorf("applyOAuthModelAlias() model = %q, want %q", resolvedModel, "gpt-5.3-codex-spark(high)")
	}
}

func TestApplyOAuthModelAlias_PerAuthAliasSkipsAPIKey(t *testing.T) {
	t.Parallel()

	mgr := NewManager(nil, nil, nil)
	mgr.SetConfig(&internalconfig.Config{})

	auth := &Auth{
		ID:       "codex-api-key-auth",
		Provider: "codex",
		Attributes: map[string]string{
			"auth_kind":     "api_key",
			"model_aliases": `[{"name":"gpt-5.3-codex-spark","alias":"gpt-5.5"}]`,
		},
	}

	resolvedModel := mgr.applyOAuthModelAlias(auth, "gpt-5.5")
	if resolvedModel != "gpt-5.5" {
		t.Errorf("applyOAuthModelAlias() model = %q, want %q", resolvedModel, "gpt-5.5")
	}
}

func TestApplyOAuthModelAlias_Devin(t *testing.T) {
	t.Parallel()

	aliases := map[string][]internalconfig.OAuthModelAlias{
		"devin": {
			{
				Name:         "devin/claude-fable-5-1",
				Alias:        "fable-5-1",
				Fork:         true,
				ForceMapping: true,
			},
		},
	}

	mgr := NewManager(nil, nil, nil)
	mgr.SetConfig(&internalconfig.Config{})
	mgr.SetOAuthModelAlias(aliases)

	auth := &Auth{ID: "devin-auth", Provider: "devin", Attributes: map[string]string{"auth_kind": "oauth"}}

	resolvedModel := mgr.applyOAuthModelAlias(auth, "fable-5-1")
	if resolvedModel != "devin/claude-fable-5-1" {
		t.Errorf("applyOAuthModelAlias() model = %q, want %q", resolvedModel, "devin/claude-fable-5-1")
	}

	// Suffix preservation with Devin thinking effort
	suffixed := mgr.applyOAuthModelAlias(auth, "fable-5-1(max)")
	if suffixed != "devin/claude-fable-5-1(max)" {
		t.Errorf("applyOAuthModelAlias() suffixed model = %q, want %q", suffixed, "devin/claude-fable-5-1(max)")
	}

	// Force mapping result
	result := mgr.applyOAuthModelAliasWithResult(auth, "fable-5-1(max)")
	if result.UpstreamModel != "devin/claude-fable-5-1(max)" {
		t.Errorf("UpstreamModel = %q, want %q", result.UpstreamModel, "devin/claude-fable-5-1(max)")
	}
	if !result.ForceMapping {
		t.Errorf("ForceMapping = false, want true")
	}
	if result.OriginalAlias != "fable-5-1" {
		t.Errorf("OriginalAlias = %q, want %q", result.OriginalAlias, "fable-5-1")
	}
}

func TestApplyOAuthModelAlias_Meta(t *testing.T) {
	t.Parallel()

	aliases := map[string][]internalconfig.OAuthModelAlias{
		"meta": {
			{
				Name:         "muse-spark-1.3",
				Alias:        "muse-latest",
				Fork:         true,
				ForceMapping: true,
			},
		},
	}

	mgr := NewManager(nil, nil, nil)
	mgr.SetConfig(&internalconfig.Config{})
	mgr.SetOAuthModelAlias(aliases)

	// Meta OAuth credentials mint an LLM API key; aliases must still apply.
	auth := &Auth{
		ID:       "meta-auth",
		Provider: "meta",
		Attributes: map[string]string{
			"auth_kind": "oauth",
			"api_key":   "LLM|minted",
			"dca_token": "dca:token",
		},
	}

	resolvedModel := mgr.applyOAuthModelAlias(auth, "muse-latest")
	if resolvedModel != "muse-spark-1.3" {
		t.Errorf("applyOAuthModelAlias() model = %q, want %q", resolvedModel, "muse-spark-1.3")
	}

	suffixed := mgr.applyOAuthModelAlias(auth, "muse-latest(max)")
	if suffixed != "muse-spark-1.3(max)" {
		t.Errorf("applyOAuthModelAlias() suffixed model = %q, want %q", suffixed, "muse-spark-1.3(max)")
	}

	result := mgr.applyOAuthModelAliasWithResult(auth, "muse-latest(max)")
	if result.UpstreamModel != "muse-spark-1.3(max)" {
		t.Errorf("UpstreamModel = %q, want %q", result.UpstreamModel, "muse-spark-1.3(max)")
	}
	if !result.ForceMapping {
		t.Errorf("ForceMapping = false, want true")
	}
	if result.OriginalAlias != "muse-latest" {
		t.Errorf("OriginalAlias = %q, want %q", result.OriginalAlias, "muse-latest")
	}
}

func TestApplyOAuthModelAlias_PluginProvider(t *testing.T) {
	t.Parallel()

	aliases := map[string][]internalconfig.OAuthModelAlias{
		"sample-provider": {{Name: "sample-model-latest", Alias: "sample-latest"}},
	}

	mgr := NewManager(nil, nil, nil)
	mgr.SetConfig(&internalconfig.Config{})
	mgr.SetOAuthModelAlias(aliases)

	auth := &Auth{ID: "sample-provider-auth", Provider: "sample-provider", Attributes: map[string]string{"auth_kind": "oauth"}}

	resolvedModel := mgr.applyOAuthModelAlias(auth, "sample-latest")
	if resolvedModel != "sample-model-latest" {
		t.Errorf("applyOAuthModelAlias() model = %q, want %q", resolvedModel, "sample-model-latest")
	}
}

func TestApplyOAuthModelAlias_PluginProviderSkipsAPIKey(t *testing.T) {
	t.Parallel()

	aliases := map[string][]internalconfig.OAuthModelAlias{
		"sample-provider": {{Name: "sample-model-latest", Alias: "sample-latest"}},
	}

	mgr := NewManager(nil, nil, nil)
	mgr.SetConfig(&internalconfig.Config{})
	mgr.SetOAuthModelAlias(aliases)

	auth := &Auth{ID: "sample-provider-auth", Provider: "sample-provider", Attributes: map[string]string{"auth_kind": "api_key"}}

	resolvedModel := mgr.applyOAuthModelAlias(auth, "sample-latest")
	if resolvedModel != "sample-latest" {
		t.Errorf("applyOAuthModelAlias() model = %q, want %q", resolvedModel, "sample-latest")
	}
}
func TestApplyOAuthModelAliasWithResult_ForceMappingUsesConfigAliasNotRequestSuffix(t *testing.T) {
	t.Parallel()
	mgr := NewManager(nil, nil, nil)
	mgr.SetOAuthModelAlias(map[string][]internalconfig.OAuthModelAlias{
		"codex": {{
			Name: "gpt-5.4", Alias: "gpt-5.4-fast", Fork: true, ForceMapping: true,
		}},
	})
	auth := &Auth{ID: "t", Provider: "codex"}
	res := mgr.applyOAuthModelAliasWithResult(auth, "gpt-5.4-fast(high)")
	if res.UpstreamModel != "gpt-5.4(high)" {
		t.Fatalf("upstream = %q want gpt-5.4(high)", res.UpstreamModel)
	}
	if res.OriginalAlias != "gpt-5.4-fast" {
		t.Fatalf("OriginalAlias = %q want gpt-5.4-fast", res.OriginalAlias)
	}
}
func TestApplyOAuthModelAliasWithResultPrefersExactSuffixedAlias(t *testing.T) {
	t.Parallel()
	manager := NewManager(nil, nil, nil)
	manager.SetOAuthModelAlias(map[string][]internalconfig.OAuthModelAlias{
		"codex": {
			{Name: "base-upstream", Alias: "public", Fork: true},
			{Name: "low-upstream", Alias: "public(low)", Fork: true, ForceMapping: true},
		},
	})
	auth := &Auth{ID: "exact-suffix", Provider: "codex"}
	result := manager.applyOAuthModelAliasWithResult(auth, "public(low)")
	if result.UpstreamModel != "low-upstream(low)" || !result.ForceMapping {
		t.Fatalf("exact suffixed alias result = %+v, want low-upstream(low) with force mapping", result)
	}
}

func TestApplyOAuthModelAliasWithResult_NoForceMappingPreservesRequestedModelInOriginalAlias(t *testing.T) {
	t.Parallel()
	mgr := NewManager(nil, nil, nil)
	mgr.SetOAuthModelAlias(map[string][]internalconfig.OAuthModelAlias{
		"codex": {{
			Name: "gpt-5.4", Alias: "gpt-5.4-fast", Fork: true, ForceMapping: false,
		}},
	})
	auth := &Auth{ID: "t", Provider: "codex"}
	res := mgr.applyOAuthModelAliasWithResult(auth, "gpt-5.4-fast(high)")
	if res.ForceMapping {
		t.Fatal("expected ForceMapping false")
	}
	if res.OriginalAlias != "gpt-5.4-fast(high)" {
		t.Fatalf("OriginalAlias = %q want requested model when force-mapping off", res.OriginalAlias)
	}
}

func TestApplyOAuthModelAlias_CaseOnlyAlias(t *testing.T) {
	t.Parallel()

	t.Run("global alias without force-mapping resolves upstream spelling", func(t *testing.T) {
		t.Parallel()
		mgr := NewManager(nil, nil, nil)
		mgr.SetConfig(&internalconfig.Config{})
		mgr.SetOAuthModelAlias(map[string][]internalconfig.OAuthModelAlias{
			"opencode-go": {{
				Name:  "minimax-m3.1-flash",
				Alias: "MiniMax-M3.1-Flash",
			}},
		})
		auth := &Auth{ID: "opencode-go-auth", Provider: "opencode-go", Attributes: map[string]string{"auth_kind": "oauth"}}

		if got := mgr.applyOAuthModelAlias(auth, "MiniMax-M3.1-Flash"); got != "minimax-m3.1-flash" {
			t.Fatalf("applyOAuthModelAlias(MiniMax-M3.1-Flash) = %q, want %q", got, "minimax-m3.1-flash")
		}
		if got := mgr.applyOAuthModelAlias(auth, "MiniMax-M3.1-Flash(high)"); got != "minimax-m3.1-flash(high)" {
			t.Fatalf("applyOAuthModelAlias(MiniMax-M3.1-Flash(high)) = %q, want %q", got, "minimax-m3.1-flash(high)")
		}
		res := mgr.applyOAuthModelAliasWithResult(auth, "MiniMax-M3.1-Flash(high)")
		if res.UpstreamModel != "minimax-m3.1-flash(high)" || res.ForceMapping {
			t.Fatalf("unexpected alias result: %+v", res)
		}
	})

	t.Run("global alias with force-mapping rewrites response alias", func(t *testing.T) {
		t.Parallel()
		mgr := NewManager(nil, nil, nil)
		mgr.SetConfig(&internalconfig.Config{})
		mgr.SetOAuthModelAlias(map[string][]internalconfig.OAuthModelAlias{
			"opencode-go": {{
				Name:         "minimax-m3.1-flash",
				Alias:        "MiniMax-M3.1-Flash",
				ForceMapping: true,
			}},
		})
		auth := &Auth{ID: "opencode-go-auth", Provider: "opencode-go", Attributes: map[string]string{"auth_kind": "oauth"}}

		res := mgr.applyOAuthModelAliasWithResult(auth, "MiniMax-M3.1-Flash(high)")
		if res.UpstreamModel != "minimax-m3.1-flash(high)" || !res.ForceMapping || res.OriginalAlias != "MiniMax-M3.1-Flash" {
			t.Fatalf("unexpected force-mapping alias result: %+v", res)
		}
	})

	t.Run("per-auth case-only alias resolves upstream spelling", func(t *testing.T) {
		t.Parallel()
		mgr := NewManager(nil, nil, nil)
		mgr.SetConfig(&internalconfig.Config{})
		auth := &Auth{
			ID:         "opencode-go-per-auth",
			Provider:   "opencode-go",
			Attributes: map[string]string{"auth_kind": "oauth"},
		}
		SetOAuthModelAliasesAttribute(auth, []internalconfig.OAuthModelAlias{{
			Name:  "minimax-m3.1-flash",
			Alias: "MiniMax-M3.1-Flash",
		}})

		if got := mgr.applyOAuthModelAlias(auth, "MiniMax-M3.1-Flash"); got != "minimax-m3.1-flash" {
			t.Fatalf("applyOAuthModelAlias(MiniMax-M3.1-Flash) = %q, want %q", got, "minimax-m3.1-flash")
		}
	})

	t.Run("per-auth case-only fork does not fall back to global alias on original name", func(t *testing.T) {
		t.Parallel()
		mgr := NewManager(nil, nil, nil)
		mgr.SetConfig(&internalconfig.Config{})
		mgr.SetOAuthModelAlias(map[string][]internalconfig.OAuthModelAlias{
			"opencode-go": {{
				Name:  "another-model",
				Alias: "MiniMax-M3.1-Flash",
			}},
		})
		auth := &Auth{
			ID:         "opencode-go-per-auth-fork",
			Provider:   "opencode-go",
			Attributes: map[string]string{"auth_kind": "oauth"},
		}
		SetOAuthModelAliasesAttribute(auth, []internalconfig.OAuthModelAlias{{
			Name:  "minimax-m3.1-flash",
			Alias: "MiniMax-M3.1-Flash",
			Fork:  true,
		}})

		if got := mgr.applyOAuthModelAlias(auth, "MiniMax-M3.1-Flash"); got != "minimax-m3.1-flash" {
			t.Fatalf("applyOAuthModelAlias(MiniMax-M3.1-Flash) = %q, want %q", got, "minimax-m3.1-flash")
		}
		if got := mgr.applyOAuthModelAlias(auth, "minimax-m3.1-flash"); got != "minimax-m3.1-flash" {
			t.Fatalf("applyOAuthModelAlias(minimax-m3.1-flash) = %q, want %q", got, "minimax-m3.1-flash")
		}
		if got := mgr.applyOAuthModelAlias(auth, "minimax-m3.1-flash(high)"); got != "minimax-m3.1-flash(high)" {
			t.Fatalf("applyOAuthModelAlias(minimax-m3.1-flash(high)) = %q, want %q", got, "minimax-m3.1-flash(high)")
		}
	})
}

func TestSetOAuthModelAliasesAttribute_ClearsStaleAttributeOnEmpty(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		cleared []internalconfig.OAuthModelAlias
	}{
		{name: "nil slice", cleared: nil},
		{name: "empty slice", cleared: []internalconfig.OAuthModelAlias{}},
		{name: "sanitized empty", cleared: []internalconfig.OAuthModelAlias{{Name: "same", Alias: "same"}, {Name: "", Alias: "ignored"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			auth := &Auth{
				ID:         "auth-clear",
				Provider:   "codex",
				Attributes: map[string]string{"auth_kind": "oauth"},
			}
			SetOAuthModelAliasesAttribute(auth, []internalconfig.OAuthModelAlias{
				{Name: "upstream", Alias: "public", Fork: true},
			})
			if _, exists := auth.Attributes[oauthModelAliasesAttributeKey]; !exists {
				t.Fatal("expected model_aliases attribute to be set before clearing")
			}

			SetOAuthModelAliasesAttribute(auth, tc.cleared)
			if got, exists := auth.Attributes[oauthModelAliasesAttributeKey]; exists {
				t.Fatalf("expected model_aliases attribute to be deleted, got %q", got)
			}
			if got := OAuthModelAliasesFromAttributes(auth.Attributes); len(got) != 0 {
				t.Fatalf("OAuthModelAliasesFromAttributes() = %+v, want empty", got)
			}
		})
	}

	// Clearing on an auth with nil Attributes must remain a safe no-op.
	emptyAuth := &Auth{ID: "nil-attrs", Provider: "codex"}
	SetOAuthModelAliasesAttribute(emptyAuth, nil)
	if emptyAuth.Attributes != nil {
		t.Fatalf("expected nil Attributes to remain nil, got %#v", emptyAuth.Attributes)
	}
}
