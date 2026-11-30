package auth

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
)

func TestSelectAntigravityModelSkipsPrefixedExcludedThinkingVariant(t *testing.T) {
	for _, mode := range []string{"memory", "local-kv"} {
		t.Run(mode, func(t *testing.T) {
			if err := kvstore.ShutdownLocal(); err != nil {
				t.Fatal(err)
			}
			if mode == "local-kv" {
				if err := kvstore.ConfigureLocal(true, filepath.Join(t.TempDir(), "state.db")); err != nil {
					t.Fatal(err)
				}
			}
			t.Cleanup(func() {
				if err := kvstore.ShutdownLocal(); err != nil {
					t.Error(err)
				}
			})
			for _, tc := range []struct {
				name     string
				prefix   string
				excluded string
				wantID   string
				wantEnum string
			}{
				{name: "canonical exclusion", prefix: "team", excluded: "gemini-review-low", wantID: "gemini-review-high", wantEnum: "HIGH_ENUM"},
				{name: "prefixed exact exclusion", prefix: "team", excluded: "team/gemini-review-low", wantID: "gemini-review-high", wantEnum: "HIGH_ENUM"},
				{name: "prefixed wildcard exclusion", prefix: "team", excluded: "team/gemini-review-*", wantID: "gemini-review-high", wantEnum: "HIGH_ENUM"},
				{name: "different prefix remains allowed", prefix: "team", excluded: "other/gemini-review-low", wantID: "gemini-review-low", wantEnum: "LOW_ENUM"},
				{name: "normalized prefixed exclusion", prefix: " /TEAM/ ", excluded: "team/gemini-review-low", wantID: "gemini-review-high", wantEnum: "HIGH_ENUM"},
				{name: "published prefix exclusion", prefix: "team/", excluded: "team//gemini-review-low", wantID: "gemini-review-high", wantEnum: "HIGH_ENUM"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					auth := &Auth{
						ID:         t.Name(),
						Provider:   "antigravity",
						Prefix:     tc.prefix,
						Status:     StatusActive,
						Attributes: map[string]string{"excluded_models": tc.excluded},
						Metadata:   map[string]any{"refresh_token": "refresh-prefix-test"},
					}
					if !StoreAntigravityModelCatalog(t.Context(), auth,
						map[string]string{"gemini-review-high": "HIGH_ENUM", "gemini-review-low": "LOW_ENUM"},
						map[string]map[string]int{"gemini-review": {"high": 32768, "low": 65536}},
						nil,
					) {
						t.Fatal("StoreAntigravityModelCatalog() = false")
					}
					got := SelectAntigravityModel(t.Context(), auth, "gemini-review-high", "low", nil)
					if got.ID != tc.wantID || got.Enum != tc.wantEnum {
						t.Fatalf("selected model = %q (%q), want %q (%q)", got.ID, got.Enum, tc.wantID, tc.wantEnum)
					}
				})
			}
		})
	}
}

func TestSameAntigravityModelCatalogScopeCredentialPrefix(t *testing.T) {
	for _, scope := range []string{"local", "home"} {
		t.Run(scope, func(t *testing.T) {
			for _, tc := range []struct {
				name   string
				before string
				after  string
				want   bool
			}{
				{name: "unchanged", before: "team", after: "team", want: true},
				{name: "changed", before: "other", after: "team"},
				{name: "added", after: "team"},
				{name: "removed", before: "team"},
				{name: "case and whitespace normalized", before: "team", after: " TEAM ", want: true},
				{name: "slash-only prefix changes routes", after: " /// "},
				{name: "trailing slash changes routes", before: "team", after: "team/"},
				{name: "leading slash changes routes", before: "team", after: "/team"},
				{name: "published prefix unchanged", before: "team/", after: " TEAM/ ", want: true},
				{name: "normalized but different", before: "other", after: " /TEAM/ "},
			} {
				t.Run(tc.name, func(t *testing.T) {
					before := &Auth{
						ID:         t.Name(),
						Provider:   "antigravity",
						Prefix:     tc.before,
						Status:     StatusActive,
						Attributes: map[string]string{"excluded_models": "team/gemini-review-low"},
						Metadata:   map[string]any{"refresh_token": "same-grant"},
					}
					if scope == "home" {
						before.Attributes[AntigravityModelEnumHomeScopeAttribute] = strings.Repeat("a", 64)
					}
					after := before.Clone()
					after.Prefix = tc.after
					if got := SameAntigravityModelCatalogScope(before, after); got != tc.want {
						t.Fatalf("SameAntigravityModelCatalogScope(%q, %q) = %v, want %v", tc.before, tc.after, got, tc.want)
					}
				})
			}
		})
	}
}

func TestSelectAntigravityModelPrefixedExclusionsAcrossDeprecatedReroutes(t *testing.T) {
	const (
		oldModel  = "gemini-deprecated"
		highModel = "gemini-replacement-high"
		lowModel  = "gemini-replacement-low"
	)
	for _, mode := range []string{"memory", "local-kv", "persisted"} {
		t.Run(mode, func(t *testing.T) {
			if err := kvstore.ShutdownLocal(); err != nil {
				t.Fatal(err)
			}
			if mode == "local-kv" {
				if err := kvstore.ConfigureLocal(true, filepath.Join(t.TempDir(), "state.db")); err != nil {
					t.Fatal(err)
				}
			}
			t.Cleanup(func() {
				if err := kvstore.ShutdownLocal(); err != nil {
					t.Error(err)
				}
			})
			for _, tc := range []struct {
				name      string
				prefix    string
				excluded  string
				level     string
				wantID    string
				wantEnum  string
				wantExp   string
				wantLimit int
			}{
				{name: "canonical replacement excluded", prefix: "team", excluded: highModel, wantID: oldModel, wantEnum: "OLD_ENUM", wantExp: "exp-old"},
				{name: "prefixed replacement excluded", prefix: "team", excluded: "team/" + highModel, wantID: oldModel, wantEnum: "OLD_ENUM", wantExp: "exp-old"},
				{name: "wildcard replacement excluded", prefix: "team", excluded: "team/gemini-replacement-*", wantID: oldModel, wantEnum: "OLD_ENUM", wantExp: "exp-old"},
				{name: "different prefix replacement allowed", prefix: "team", excluded: "other/" + highModel, wantID: highModel, wantEnum: "HIGH_ENUM", wantExp: "exp-high"},
				{name: "published prefix replacement excluded", prefix: "team/", excluded: "team//" + highModel, wantID: oldModel, wantEnum: "OLD_ENUM", wantExp: "exp-old"},
				{name: "normalized prefix replacement excluded", prefix: " /TEAM/ ", excluded: "team/" + highModel, wantID: oldModel, wantEnum: "OLD_ENUM", wantExp: "exp-old"},
				{name: "excluded source allows replacement", prefix: "team", excluded: "team/" + oldModel, wantID: highModel, wantEnum: "HIGH_ENUM", wantExp: "exp-high"},
				{name: "replacement thinking variant excluded", prefix: "team", excluded: "team/" + lowModel, level: "low", wantID: highModel, wantEnum: "HIGH_ENUM", wantExp: "exp-high"},
				{name: "replacement thinking variant allowed", prefix: "team", excluded: "other/" + lowModel, level: "low", wantID: lowModel, wantEnum: "LOW_ENUM", wantExp: "exp-low", wantLimit: 65536},
			} {
				if mode == "persisted" && tc.level != "" {
					continue // Persisted capability hints do not contain thinking groups.
				}
				t.Run(tc.name, func(t *testing.T) {
					auth := &Auth{
						ID:       t.Name(),
						Provider: "antigravity",
						Prefix:   tc.prefix,
						Status:   StatusActive,
						Attributes: map[string]string{
							"excluded_models": tc.excluded,
							"base_url":        "https://ccpa.example",
						},
						Metadata: map[string]any{"refresh_token": "refresh-deprecation", "project_id": "project-deprecation"},
					}
					reroutes := map[string]string{oldModel: highModel}
					enums := map[string]string{oldModel: "HIGH_ENUM"}
					if mode == "persisted" {
						auth.Metadata["antigravity_capability_hints"] = map[string]any{
							"project_id":                "project-deprecation",
							"endpoint":                  AntigravityEffectiveModelProbeBaseURLs(auth)[0],
							"grant_fingerprint":         AntigravityAuthGrantFingerprint(auth),
							"deprecated_model_reroutes": reroutes,
							"deprecated_model_enums":    enums,
						}
					} else if !StoreAntigravityModelCatalogFull(t.Context(), auth,
						map[string]string{oldModel: "OLD_ENUM", highModel: "HIGH_ENUM", lowModel: "LOW_ENUM"},
						map[string]map[string]int{"gemini-replacement": {"high": 32768, "low": 65536}},
						map[string]bool{lowModel: true}, reroutes, enums,
						&AntigravityAICodeCatalogMetadata{
							Experiences: map[string]string{oldModel: "exp-old", highModel: "exp-high", lowModel: "exp-low"},
							FlagsLoaded: true,
						},
					) {
						t.Fatal("StoreAntigravityModelCatalogFull() = false")
					}
					got := SelectAntigravityModel(t.Context(), auth, oldModel, tc.level, nil)
					wantEnum := tc.wantEnum
					if mode == "persisted" && tc.wantID == oldModel {
						wantEnum = ""
					}
					if got.ID != tc.wantID || got.Enum != wantEnum || got.MaxOutputTokens != tc.wantLimit || got.WebSearch != (tc.wantLimit > 0) {
						t.Fatalf("selection = %+v, want model=%s enum=%s limit=%d", got, tc.wantID, wantEnum, tc.wantLimit)
					}
					if mode != "persisted" && (got.AICodeExperience != tc.wantExp || !got.AICodeFlagsLoaded) {
						t.Fatalf("AICode metadata lost after selection: %+v, want experience=%s and loaded flags", got, tc.wantExp)
					}
				})
			}
		})
	}
}
