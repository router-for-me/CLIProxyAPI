package auth

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestPublishedModelRouteSuffix(t *testing.T) {
	for _, tc := range []struct {
		provider, request, base, source, aliasSource, upstream string
	}{
		{"copilot", "public(high)", "public", "target", "", "target(high)"},
		{"copilot", "public(unknown)", "", "literal", "", "literal(unknown)"},
		{"devin", "public(unknown)", "public", "target", "alias(medium)", "target(medium)"},
		{"devin", "public(8192)", "public", "target(low)", "alias(medium)", "target(low)"},
		{"copilot", "public(low)", "public", "", "", ""},
	} {
		t.Run(tc.provider+"/"+tc.request, func(t *testing.T) {
			exact, fallback := PublishedModelCandidates(tc.provider, " "+tc.request+" ")
			if exact != tc.request || fallback != tc.base {
				t.Fatalf("route candidates = %q, %q", exact, fallback)
			}
			if got := PublishedExecutionModel(tc.source, tc.aliasSource, tc.request); got != tc.upstream {
				t.Fatalf("execution model = %q, want %q", got, tc.upstream)
			}
		})
	}
}

func TestCredentialConfigCatalogAndExecution(t *testing.T) {
	entries := []config.GeminiKey{
		{APIKey: "Shared", BaseURL: "https://svc.test/A", Prefix: "first"},
		{APIKey: "Shared", BaseURL: "https://svc.test/A", Prefix: "second"},
		{APIKey: "Shared", BaseURL: "https://svc.test/B"},
	}
	for _, tc := range []struct {
		name, source, index, key, base string
		catalog, execution             *config.GeminiKey
	}{
		{"valid index", "config:gemini", "0", "Shared", "https://svc.test/A", &entries[0], &entries[0]},
		{"non-config source", "file", "0", "Shared", "https://svc.test/A", &entries[0], &entries[1]},
		{"reordered endpoints", "config:gemini", "0", "Shared", "https://SVC.test/B", &entries[2], &entries[2]},
		{"removed endpoint", "config:gemini", "0", "Shared", "https://svc.test/C", nil, &entries[0]},
		{"case-sensitive path", "config:gemini", "1", "Shared", "https://svc.test/a", nil, &entries[1]},
		{"case-sensitive key", "config:gemini", "1", "shared", "https://svc.test/A", nil, &entries[1]},
		{"keyless config", "config:gemini", "0", "", "https://svc.test/A", nil, &entries[0]},
		{"legacy keyless", "file", "", "", "https://svc.test/A", &entries[0], &entries[1]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &Auth{Provider: "gemini", Prefix: "second", Attributes: map[string]string{
				AttributeSource: tc.source, AttributeConfigIndex: tc.index,
				AttributeAPIKey: tc.key, "base_url": tc.base,
			}}
			if got := ResolveCatalogAPIKeyConfig(entries, a); got != tc.catalog {
				t.Errorf("catalog entry = %p, want %p", got, tc.catalog)
			}
			if got := ResolveAPIKeyConfig(entries, a); got != tc.execution {
				t.Errorf("execution entry = %p, want %p", got, tc.execution)
			}
		})
	}
}

func TestCredentialRetryWindows(t *testing.T) {
	for _, tc := range []struct {
		name           string
		metadata       map[string]any
		fallback, want int
	}{
		{"inherit", nil, 3, 3},
		{"negative default", nil, -1, 0},
		{"explicit zero", map[string]any{"request_retry": 0}, 4, 0},
		{"legacy field", map[string]any{"request-retry": 2}, 1, 2},
		{"negative override", map[string]any{"request_retry": -1}, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &Auth{Metadata: tc.metadata}
			if got := EffectiveRequestRetryLimit(a, tc.fallback); got != tc.want {
				t.Fatalf("limit = %d, want %d", got, tc.want)
			}
			if !RequestRetryRoundAllowed(a, 0, tc.fallback) || !RequestRetryRoundAllowed(a, tc.want, tc.fallback) || RequestRetryRoundAllowed(a, tc.want+1, tc.fallback) {
				t.Fatal("retry window must include the initial and last allowed round")
			}
		})
	}
}

func TestCredentialConfigLegacyCatalogEndpointFallback(t *testing.T) {
	entries := []config.ClaudeKey{{APIKey: "key", BaseURL: "https://svc.test"}}
	for _, provider := range []string{"claude", "vertex", "gemini", "gemini-interactions", "codex", "xai", "meta"} {
		t.Run(provider, func(t *testing.T) {
			a := &Auth{Provider: provider, Attributes: map[string]string{AttributeAPIKey: "key"}}
			want := provider == "claude" || provider == "vertex"
			if got := ResolveCatalogAPIKeyConfig(entries, a); (got != nil) != want {
				t.Fatalf("legacy endpoint fallback = %t, want %t", got != nil, want)
			}
		})
	}
}

func TestCredentialConfigOpenAICompatibility(t *testing.T) {
	entries := []config.OpenAICompatibility{
		{Name: "same", BaseURL: "https://svc.test/A", Disabled: true},
		{Name: "same", BaseURL: "https://svc.test/A"},
		{Name: "same", BaseURL: "https://svc.test/B"},
	}
	for _, tc := range []struct {
		name, source, index, base string
		catalog, execution        *config.OpenAICompatibility
	}{
		{"same name", "config:same", "2", "https://SVC.test/B", &entries[2], &entries[2]},
		{"stale index", "config:same", "1", "https://svc.test/B", &entries[2], &entries[1]},
		{"disabled", "config:same", "0", "https://svc.test/A", &entries[1], &entries[1]},
		{"untrusted index", "file", "2", "https://svc.test/A", &entries[1], &entries[1]},
		{"removed endpoint", "config:same", "3", "https://svc.test/a", nil, &entries[1]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &Auth{Provider: "openai-compatibility", Attributes: map[string]string{
				AttributeSource: tc.source, AttributeConfigIndex: tc.index, "base_url": tc.base,
			}}
			if got := ResolveCatalogOpenAICompatConfig(entries, a, "same"); got != tc.catalog {
				t.Errorf("catalog entry = %p, want %p", got, tc.catalog)
			}
			if got := ResolveOpenAICompatConfig(entries, a, "", "same"); got != tc.execution {
				t.Errorf("execution entry = %p, want %p", got, tc.execution)
			}
		})
	}
}
