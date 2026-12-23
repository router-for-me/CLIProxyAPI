package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func saveAfterChange(t *testing.T, raw string, change func(*Config)) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(file, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(file)
	if err != nil {
		t.Fatal(err)
	}
	change(cfg)
	if err = SaveConfigPreserveComments(file, cfg); err != nil {
		t.Fatal(err)
	}
	out, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func TestPatchedSaveTouchesOnlyTheChangedKey(t *testing.T) {
	for name, raw := range map[string]string{
		"legacy": "# header comment\nport: 8317 # keep inline\n\n# section comment\ndebug: false\nmy-custom-root:\n  nested: 1\n",
		"v8":     "config-version: 8\n# header comment\nserver:\n  port: 8317 # keep inline\n  my-server-knob: 1\n# section comment\nobservability:\n  logs:\n    debug: false\nmy-custom-root:\n  nested: 1\n",
	} {
		t.Run(name, func(t *testing.T) {
			out := saveAfterChange(t, raw, func(cfg *Config) { cfg.Debug = true })
			for _, want := range []string{"# header comment", "# keep inline", "# section comment", "my-custom-root:", "nested: 1", "debug: true"} {
				if !strings.Contains(out, want) {
					t.Fatalf("missing %q in:\n%s", want, out)
				}
			}
			if name == "v8" && !strings.Contains(out, "my-server-knob: 1") {
				t.Fatalf("unknown nested key lost:\n%s", out)
			}
			for _, unwanted := range []string{"credential-in-flight", "credential-concurrency", "request-retry", "ws-auth", "disable-cooling", "\n#my-custom-root", "# my-custom-root"} {
				if strings.Contains(out, unwanted) {
					t.Fatalf("unexpected %q written to:\n%s", unwanted, out)
				}
			}
			if strings.Count(out, "\n")-strings.Count(raw, "\n") > 3 { // changed key plus the server-id block LoadConfig adds
				t.Fatalf("save added more than the changed line:\n%s", out)
			}
		})
	}
}

func TestPatchedSaveWithoutChangesKeepsBytesSemantically(t *testing.T) {
	raw := "config-version: 8\nserver:\n  port: 8317\nmy-custom-root: {a: 1}\n"
	out := saveAfterChange(t, raw, func(*Config) {})
	if strings.Contains(out, "#") || !strings.Contains(out, "my-custom-root") {
		t.Fatalf("no-op save altered the document:\n%s", out)
	}
}

func TestPatchedSaveWritesExplicitFalseOverTrueDefault(t *testing.T) {
	out := saveAfterChange(t, "port: 8317\n", func(cfg *Config) { cfg.Claude.Cloak.CallerSystemAsReminder = false })
	cfg, err := ParseConfigBytes([]byte(out))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Claude.Cloak.CallerSystemAsReminder {
		t.Fatalf("explicit false was not persisted:\n%s", out)
	}
}

func TestPatchedSaveNoOpKeepsFileBytes(t *testing.T) {
	for name, raw := range map[string]string{
		"legacy": "# top\nport: 8317 # inline\n\nmy-root: {a: 1}\n",
		"v8":     "config-version: 8\nserver:\n  port: 8317 # inline\n  my-knob: 1\napi-keys:\n  claude:\n    - base-url: https://api.anthropic.com\n      keys:\n        - api-key: sk-test\n",
	} {
		t.Run(name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(file, []byte(raw), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadConfig(file)
			if err != nil {
				t.Fatal(err)
			}
			loaded, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			if err = SaveConfigPreserveComments(file, cfg); err != nil {
				t.Fatal(err)
			}
			saved, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			if string(saved) != string(loaded) {
				t.Fatalf("no-op save changed the file.\nbefore:\n%s\nafter:\n%s", loaded, saved)
			}
		})
	}
}

func TestPatchedSaveKeepsUnknownKeysWhenMigrateRequestedOnV8File(t *testing.T) {
	raw := "config-version: 8\nserver:\n  port: 8317\nmy-custom-root: {a: 1}\n"
	file := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(file, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(file)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Debug = true
	if err = SaveConfigPreserveComments(file, cfg, true); err != nil {
		t.Fatal(err)
	}
	out, _ := os.ReadFile(file)
	if !strings.Contains(string(out), "\nmy-custom-root:") || strings.Contains(string(out), "# my-custom-root") {
		t.Fatalf("unknown root key was archived on a v8 save:\n%s", out)
	}
}

func TestPatchedSaveEmptiedOAuthMapStaysExplicit(t *testing.T) {
	out := saveAfterChange(t, "config-version: 8\noauth:\n  excluded-models: {codex: [blocked]}\n", func(cfg *Config) { cfg.OAuthExcludedModels = nil })
	if !strings.Contains(out, "excluded-models: {}") {
		t.Fatalf("emptied map was dropped:\n%s", out)
	}
}

func TestPatchedSavePluginConfigReplacedAsUnit(t *testing.T) {
	raw := "plugins:\n  configs:\n    alpha:\n      keep: 1 # note\n    beta:\n      x: 1\n"
	out := saveAfterChange(t, raw, func(cfg *Config) {
		delete(cfg.Plugins.Configs, "beta")
	})
	if strings.Contains(out, "beta") || !strings.Contains(out, "alpha:") || !strings.Contains(out, "# note") {
		t.Fatalf("unexpected plugin config result:\n%s", out)
	}
}

func TestPatchedSaveGroupedCredentialFamilyInV8File(t *testing.T) {
	raw := "config-version: 8\napi-keys:\n  claude:\n    - base-url: https://api.anthropic.com\n      keys:\n        - api-key: sk-one\n"
	out := saveAfterChange(t, raw, func(cfg *Config) {
		cfg.ClaudeKey = append(cfg.ClaudeKey, ClaudeKey{APIKey: "sk-two", BaseURL: "https://api.anthropic.com"})
	})
	if strings.Contains(out, "\nclaude-api-key:") || !strings.Contains(out, "sk-two") || !strings.Contains(out, "sk-one") {
		t.Fatalf("credential family not written in the file's grouped layout:\n%s", out)
	}
}

func TestPatchedSaveKeepsUnknownKeysInEditedListEntries(t *testing.T) {
	raw := "gemini-api-key:\n  - api-key: a\n    custom-unknown: keep\n  - api-key: b\n    custom-unknown: keep2\n"
	out := saveAfterChange(t, raw, func(cfg *Config) { cfg.GeminiKey[1].BaseURL = "https://example.test" })
	if strings.Count(out, "custom-unknown") != 2 || !strings.Contains(out, "https://example.test") {
		t.Fatalf("unknown list-entry keys were dropped or edit lost:\n%s", out)
	}
}

func TestPatchedSaveRemovesKnownKeyFromListEntry(t *testing.T) {
	raw := "gemini-api-key:\n  - api-key: a\n    base-url: https://x.test\n    custom-unknown: keep\n"
	out := saveAfterChange(t, raw, func(cfg *Config) { cfg.GeminiKey[0].BaseURL = "" })
	if strings.Contains(out, "base-url") || !strings.Contains(out, "custom-unknown: keep") {
		t.Fatalf("known key not removed or unknown key lost:\n%s", out)
	}
}

func TestPatchedSaveWritesZeroOverNonZeroDefault(t *testing.T) {
	out := saveAfterChange(t, "port: 8317\n", func(cfg *Config) { cfg.ErrorLogsMaxFiles = 0 })
	cfg, err := ParseConfigBytes([]byte(out))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ErrorLogsMaxFiles != 0 {
		t.Fatalf("zero over default dropped:\n%s", out)
	}
}

func TestPatchedSaveKeepsUnknownKeysWhenCredentialIdentityEdited(t *testing.T) {
	raw := "gemini-api-key:\n  - api-key: A\n    base-url: http://a\n    x-unknown: 1 # why\n"
	out := saveAfterChange(t, raw, func(cfg *Config) { cfg.GeminiKey[0].APIKey = "Z" })
	if !strings.Contains(out, "api-key: Z") || !strings.Contains(out, "x-unknown: 1") || !strings.Contains(out, "# why") {
		t.Fatalf("identity edit lost unknown key or comment:\n%s", out)
	}
}

func TestPatchedSaveKeepsUnknownKeysInSurvivingNestedEntries(t *testing.T) {
	raw := "gemini-api-key:\n  - api-key: A\n    models:\n      - name: m1\n        x-unk: 1\n      - name: m2\n        x-unk: 2\n"
	out := saveAfterChange(t, raw, func(cfg *Config) { cfg.GeminiKey[0].Models = cfg.GeminiKey[0].Models[1:] })
	if strings.Contains(out, "m1") || !strings.Contains(out, "x-unk: 2") {
		t.Fatalf("nested removal dropped a surviving entry's unknown key:\n%s", out)
	}
}

func TestRenderPatchedNoOpIsByteIdentical(t *testing.T) {
	raw := "# top\nport: 8317   # spaced\n\nmy-root: {a: 1}\n"
	cfg, err := ParseConfigBytes([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	out, err := renderConfigSavePatched([]byte(raw), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != raw {
		t.Fatalf("no-op save changed bytes:\n%q\n%q", raw, out)
	}
}

func TestPatchedSaveChangesExactlyOneLine(t *testing.T) {
	for name, raw := range map[string]string{
		"legacy": "# header\nport: 8317   # inline\n\n\n# section\ndebug: false # why\nmy-root:\n  nested: 1\n",
		"v8":     "config-version: 8\n\n# header\nserver:\n  port: 8317   # inline\n\nobservability:\n  logs:\n    # section\n    debug: false # why\n\nmy-root:\n  nested: 1\n",
	} {
		t.Run(name, func(t *testing.T) {
			cfg, err := ParseConfigBytes([]byte(raw))
			if err != nil {
				t.Fatal(err)
			}
			cfg.Debug = true
			out, err := renderConfigSavePatched([]byte(raw), cfg)
			if err != nil {
				t.Fatal(err)
			}
			before, after := strings.Split(raw, "\n"), strings.Split(string(out), "\n")
			if len(before) != len(after) {
				t.Fatalf("line count changed:\n%s", out)
			}
			changed := 0
			for i := range before {
				if before[i] != after[i] {
					changed++
					if after[i] != strings.Replace(before[i], "false", "true", 1) {
						t.Fatalf("unexpected edit %q -> %q", before[i], after[i])
					}
				}
			}
			if changed != 1 {
				t.Fatalf("%d lines changed:\n%s", changed, out)
			}
		})
	}
}

func TestStartupOnlyAppendsServerIDWithoutReformatting(t *testing.T) {
	for name, raw := range map[string]string{
		"legacy": "# top\nport: 8317   # spaced\n\n\ndebug: false\nmy-root: {a: 1}\n",
		"v8":     "config-version: 8\n# top\nserver:\n    port: 8317   # spaced\n\n\nobservability:\n  logs:\n    debug: false\n",
	} {
		t.Run(name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(file, []byte(raw), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadConfig(file)
			if err != nil {
				t.Fatal(err)
			}
			first, _ := os.ReadFile(file)
			if cfg.ServerID == "" || !strings.Contains(string(first), cfg.ServerID) {
				t.Fatalf("server id was not persisted:\n%s", first)
			}
			stripped := strings.Replace(string(first), cfg.ServerID, "ID", 1)
			for _, line := range strings.Split(raw, "\n") {
				if line != "" && !strings.Contains(stripped, line) {
					t.Fatalf("startup altered line %q:\n%s", line, first)
				}
			}
			if _, err = LoadConfig(file); err != nil {
				t.Fatal(err)
			}
			second, _ := os.ReadFile(file)
			if string(second) != string(first) {
				t.Fatalf("a second load rewrote the file:\n%s\n---\n%s", first, second)
			}
		})
	}
}

const groupedClaudeFile = "config-version: 8\napi-keys:\n  claude:\n    # shared endpoint\n    - name: main # group comment\n      base-url: https://api.anthropic.com\n      keys:\n        - api-key: sk-one # first key\n          x-key-unknown: 1\n        - api-key: sk-two\n    - name: other\n      base-url: https://other.example\n      keys:\n        - api-key: sk-three\n"

func TestPatchedSaveEditsGroupedKeyInPlace(t *testing.T) {
	out := saveAfterChange(t, groupedClaudeFile, func(cfg *Config) { cfg.ClaudeKey[1].Prefix = "team" })
	for _, want := range []string{"# shared endpoint", "# group comment", "# first key", "x-key-unknown: 1", "name: other", "prefix: team"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "claude-1") {
		t.Fatalf("family was regrouped:\n%s", out)
	}
}

func TestPatchedSaveAddsAndRemovesGroupedKeys(t *testing.T) {
	out := saveAfterChange(t, groupedClaudeFile, func(cfg *Config) {
		cfg.ClaudeKey = append(cfg.ClaudeKey[:1], cfg.ClaudeKey[2:]...)
		cfg.ClaudeKey = append(cfg.ClaudeKey, ClaudeKey{APIKey: "sk-new", BaseURL: "https://other.example"})
	})
	if strings.Contains(out, "sk-two") || !strings.Contains(out, "sk-new") || !strings.Contains(out, "# first key") {
		t.Fatalf("unexpected grouped result:\n%s", out)
	}
	cfg, err := ParseConfigBytes([]byte(out))
	if err != nil || len(cfg.ClaudeKey) != 3 {
		t.Fatalf("effective keys wrong: %v %d\n%s", err, len(cfg.ClaudeKey), out)
	}
}

func TestPatchedSaveEditedGroupedIdentityKeepsUnknownKeys(t *testing.T) {
	out := saveAfterChange(t, groupedClaudeFile, func(cfg *Config) { cfg.ClaudeKey[0].APIKey = "sk-renamed" })
	if !strings.Contains(out, "sk-renamed") || !strings.Contains(out, "x-key-unknown: 1") || !strings.Contains(out, "# first key") {
		t.Fatalf("identity edit lost the key's data:\n%s", out)
	}
}

func TestPatchedSaveUpdatesOlderV8AliasSpellingInPlace(t *testing.T) {
	raw := "config-version: 8\noauth:\n  providers:\n    claude:\n      header-defaults:\n        user-agent: X # keep\n"
	out := saveAfterChange(t, raw, func(cfg *Config) { cfg.ClaudeHeaderDefaults.UserAgent = "Y" })
	cfg, err := ParseConfigBytes([]byte(out))
	if err != nil || cfg.ClaudeHeaderDefaults.UserAgent != "Y" {
		t.Fatalf("alias edit was lost: %v\n%s", err, out)
	}
	if strings.Contains(out, "upstream:") || !strings.Contains(out, "# keep") {
		t.Fatalf("alias edit created a duplicate or lost the comment:\n%s", out)
	}
	cleared := saveAfterChange(t, raw, func(cfg *Config) { cfg.ClaudeHeaderDefaults.UserAgent = "" })
	after, err := ParseConfigBytes([]byte(cleared))
	if err != nil || after.ClaudeHeaderDefaults.UserAgent != "" {
		t.Fatalf("clearing the alias value was lost: %v\n%s", err, cleared)
	}
}

func TestPatchedSaveReorderedCredentialsKeepTrailingComment(t *testing.T) {
	raw := "gemini-api-key:\n  - api-key: A\n  - api-key: B\n  # - api-key: C\n"
	out := saveAfterChange(t, raw, func(cfg *Config) { cfg.GeminiKey[0], cfg.GeminiKey[1] = cfg.GeminiKey[1], cfg.GeminiKey[0] })
	if strings.Count(out, "# - api-key: C") != 1 {
		t.Fatalf("commented-out entry duplicated or lost:\n%s", out)
	}
}

func TestValidateV8ChangeAllowsNewSubKeysUnderExistingUnknownRoot(t *testing.T) {
	before := []byte("config-version: 8\nhome: {a: 1}\nserver: {port: 8317}\n")
	after := []byte("config-version: 8\nhome: {a: 1, b: 2}\nserver: {port: 8317}\n")
	if err := ValidateV8ConfigChange(before, after); err != nil {
		t.Fatalf("sub-keys of a tolerated unknown root were rejected: %v", err)
	}
	if err := ValidateV8ConfigChange(before, []byte("config-version: 8\nhome: {a: 1}\nbrand-new: 1\nserver: {port: 8317}\n")); err == nil {
		t.Fatal("a newly introduced unknown root was accepted")
	}
}

func TestPatchedSaveReplacingListItemKeepsEverythingElse(t *testing.T) {
	raw := "# top\nport: 8317   # spaced\n\n\n# client keys\napi-keys:\n  - c1\n  - c2\n\n# debug\ndebug: false\n"
	out := saveAfterChange(t, raw, func(cfg *Config) { cfg.APIKeys = []string{"c1", "c3"} })
	for _, want := range []string{"port: 8317   # spaced", "\n\n\n# client keys\napi-keys:\n  - c1\n  - c3\n\n# debug\n", "# top"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q:\n%s", want, out)
		}
	}
}

func TestPatchedSaveInsertsAtFrontAndReordersWithoutLosingNeighbours(t *testing.T) {
	raw := "gemini-api-key:\n  # first\n  - api-key: A\n\n  # second\n  - api-key: B\n  # end of list\nafter: 1\n"
	front := saveAfterChange(t, raw, func(cfg *Config) {
		cfg.GeminiKey = append([]GeminiKey{{APIKey: "Z"}}, cfg.GeminiKey...)
	})
	for _, want := range []string{"# first", "# second", "# end of list", "api-key: Z", "api-key: A", "api-key: B"} {
		if strings.Count(front, want) != 1 {
			t.Fatalf("%q appears %d times:\n%s", want, strings.Count(front, want), front)
		}
	}
	if strings.Index(front, "api-key: Z") > strings.Index(front, "api-key: A") {
		t.Fatalf("new entry is not first:\n%s", front)
	}
	swapped := saveAfterChange(t, raw, func(cfg *Config) { cfg.GeminiKey[0], cfg.GeminiKey[1] = cfg.GeminiKey[1], cfg.GeminiKey[0] })
	if strings.Count(swapped, "# end of list") != 1 || strings.Index(swapped, "api-key: B") > strings.Index(swapped, "api-key: A") {
		t.Fatalf("reorder lost or duplicated comments:\n%s", swapped)
	}
}

func TestPatchedSaveGroupedInsertKeepsPositionAndWritesNoEmptyKeys(t *testing.T) {
	out := saveAfterChange(t, groupedClaudeFile, func(cfg *Config) {
		cfg.ClaudeKey = append(cfg.ClaudeKey[:1], append([]ClaudeKey{{APIKey: "sk-mid", BaseURL: "https://api.anthropic.com"}}, cfg.ClaudeKey[1:]...)...)
	})
	if strings.Contains(out, `proxy-url: ""`) || strings.Contains(out, "models: []") {
		t.Fatalf("empty keys written:\n%s", out)
	}
	cfg, err := ParseConfigBytes([]byte(out))
	if err != nil || len(cfg.ClaudeKey) != 4 || cfg.ClaudeKey[1].APIKey != "sk-mid" {
		t.Fatalf("effective order wrong: %v\n%s", err, out)
	}
	if !strings.Contains(out, "# first key") {
		t.Fatalf("comment lost:\n%s", out)
	}
}

func TestPatchedSaveDeletingListItemLeavesNoDoubleBlankLine(t *testing.T) {
	raw := "gemini-api-key:\n  - api-key: A\n\n  - api-key: B\n\n  - api-key: C\nafter: 1\n"
	out := saveAfterChange(t, raw, func(cfg *Config) { cfg.GeminiKey = append(cfg.GeminiKey[:1], cfg.GeminiKey[2:]...) })
	if strings.Contains(out, "\n\n\n") || strings.Contains(out, "api-key: B") {
		t.Fatalf("unexpected result:\n%s", out)
	}
}

func TestPatchedSaveEditsOnePayloadRuleWithoutRewritingItsSiblings(t *testing.T) {
	raw := "payload:\n  override:\n    # first\n    - models:\n        - name: a\n      params:\n        x: 1\n    # second\n    - models:\n        - name: b   # bc\n      params:\n        y: 1\n"
	out := saveAfterChange(t, raw, func(cfg *Config) { cfg.Payload.Override[1].Params["y"] = 2 })
	for _, want := range []string{"# first", "# second", "# bc", "y: 2", "x: 1"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q:\n%s", want, out)
		}
	}
	for _, junk := range []string{`protocol: ""`, "headers: {}", "match: []", "from-protocol"} {
		if strings.Contains(out, junk) {
			t.Fatalf("empty key %q written:\n%s", junk, out)
		}
	}
}

const payloadRulesFile = "payload:\n  override:\n    # rule A\n    - models:\n        - name: gpt-*\n      params:\n        x: 1\n      my-note: a\n    # rule B\n    - models:\n        - name: claude-*\n      params:\n        y: 1\n      my-note: b\n"

func TestPatchedSaveDeletingAListEntryKeepsTheRightCommentsAndUnknownKeys(t *testing.T) {
	out := saveAfterChange(t, payloadRulesFile, func(cfg *Config) { cfg.Payload.Override = cfg.Payload.Override[1:] })
	if strings.Contains(out, "rule A") || strings.Contains(out, "my-note: a") || strings.Contains(out, "gpt-*") ||
		!strings.Contains(out, "# rule B") || !strings.Contains(out, "my-note: b") || !strings.Contains(out, "claude-*") {
		t.Fatalf("comment or unknown key attached to the wrong entry:\n%s", out)
	}
}

func TestPatchedSaveInsertingAtListFrontKeepsExistingEntriesIntact(t *testing.T) {
	out := saveAfterChange(t, payloadRulesFile, func(cfg *Config) {
		rule := cfg.Payload.Override[0]
		rule.Models = []PayloadModelRule{{Name: "x-*"}}
		rule.Params = map[string]any{"z": 1}
		cfg.Payload.Override = append([]PayloadRule{rule}, cfg.Payload.Override...)
	})
	for _, want := range []string{"# rule A", "my-note: a", "# rule B", "my-note: b", "x-*", "gpt-*", "claude-*"} {
		if strings.Count(out, want) != 1 {
			t.Fatalf("%q appears %d times:\n%s", want, strings.Count(out, want), out)
		}
	}
	if strings.Index(out, "# rule A") > strings.Index(out, "gpt-*") || strings.Index(out, "# rule B") > strings.Index(out, "claude-*") {
		t.Fatalf("a comment moved to another entry:\n%s", out)
	}
}

func TestPatchedSaveDuplicateIdentityListEntriesKeepTheirOwnData(t *testing.T) {
	raw := "gemini-api-key:\n  # first\n  - api-key: k1\n    base-url: https://a.example\n    my-note: one\n  # second\n  - api-key: k1\n    base-url: https://b.example\n    my-note: two\n"
	out := saveAfterChange(t, raw, func(cfg *Config) { cfg.GeminiKey = cfg.GeminiKey[1:] })
	if strings.Contains(out, "# first") || strings.Contains(out, "my-note: one") || strings.Contains(out, "a.example") ||
		!strings.Contains(out, "# second") || !strings.Contains(out, "my-note: two") || !strings.Contains(out, "b.example") {
		t.Fatalf("duplicate-identity entries got mixed up:\n%s", out)
	}
}

func saveExpectingRefusal(t *testing.T, raw string, change func(*Config)) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(file, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(file)
	if err != nil {
		t.Fatal(err)
	}
	loaded, _ := os.ReadFile(file)
	change(cfg)
	if err = SaveConfigPreserveComments(file, cfg); err == nil {
		after, _ := os.ReadFile(file)
		t.Fatalf("expected the save to be refused, file is now:\n%s", after)
	}
	after, _ := os.ReadFile(file)
	if string(after) != string(loaded) {
		t.Fatalf("a refused save changed the file:\n%s", after)
	}
}

func TestPatchedSaveRefusesToEditAListHoldingEntriesTheLoaderDropped(t *testing.T) {
	// The empty api-key entry is dropped at load, so entries cannot be told apart safely.
	raw := "gemini-api-key:\n  - api-key: k1\n    prefix: /team/\n    x-unknown: u1\n  - x-note: placeholder\n  - api-key: k2\n"
	cfg, err := ParseConfigBytes([]byte(raw))
	if err != nil || len(cfg.GeminiKey) != 2 {
		t.Fatalf("fixture must load two keys: %v %d", err, len(cfg.GeminiKey))
	}
	saveExpectingRefusal(t, raw, func(cfg *Config) { cfg.GeminiKey[0].ProxyURL = "http://p" })
}

func TestPatchedSaveReorderPlusEditInAListWithoutIdentityDoesNotMixEntries(t *testing.T) {
	out := saveAfterChange(t, payloadRulesFile, func(cfg *Config) {
		rules := cfg.Payload.Override
		edited := rules[1]
		edited.Params = map[string]any{"y": 9}
		fresh := PayloadRule{Models: []PayloadModelRule{{Name: "new-*"}}, Params: map[string]any{"n": 1}}
		cfg.Payload.Override = []PayloadRule{edited, fresh, rules[0]}
	})
	// Entry-specific unknown keys must never move onto a different rule.
	// An entry that is both reordered and edited loses its own unknown keys, but they never move to another rule.
	if strings.Contains(out, "my-note: b") && strings.Index(out, "my-note: b") < strings.Index(out, "claude-*") {
		t.Fatalf("unknown key left its rule:\n%s", out)
	}
	if strings.Count(out, "my-note: a") != 1 || strings.Index(out, "my-note: a") < strings.Index(out, "gpt-*") || strings.Index(out, "# rule A") > strings.Index(out, "gpt-*") {
		t.Fatalf("rule A lost its comment or note:\n%s", out)
	}
}

func TestPatchedSaveKeepsALoaderDroppedListAndAddsToIt(t *testing.T) {
	raw := "oauth-request-scoped-errors:\n  codex:\n    # draft, fix later\n    - status: 0\n      match: [draft]\n      action: stop\n      x-note: keep\n"
	cfg, err := ParseConfigBytes([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.OAuthRequestScopedErrors["codex"]) != 0 {
		t.Fatal("fixture must make the loader drop the draft rule")
	}
	out := saveAfterChange(t, raw, func(cfg *Config) {
		cfg.OAuthRequestScopedErrors = map[string][]RequestScopedErrorRule{"codex": {{Status: 429, Match: []string{"limit"}, Action: "retry"}}}
	})
	for _, want := range []string{"# draft, fix later", "x-note: keep", "status: 429"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q:\n%s", want, out)
		}
	}
}

func TestPatchedSaveChannelKeysInOtherCaseAreEditedInPlace(t *testing.T) {
	raw := "oauth-model-alias:\n  Codex:\n    - name: old-model\n      alias: shortcut\n"
	out := saveAfterChange(t, raw, func(cfg *Config) { cfg.OAuthModelAlias["codex"][0].Name = "new-model" })
	if strings.Count(strings.ToLower(out), "codex:") != 1 || !strings.Contains(out, "new-model") || strings.Contains(out, "old-model") {
		t.Fatalf("edit created a second channel key or was lost:\n%s", out)
	}
}

func TestPatchedSaveUnchangedFieldsOfAnEditedEntryKeepTheirText(t *testing.T) {
	raw := "gemini-api-key:\n  - api-key: k1\n    prefix: \"/team/\"\n    excluded-models: [GPT-4 # big\n      , gpt-4]\n"
	out := saveAfterChange(t, raw, func(cfg *Config) { cfg.GeminiKey[0].ProxyURL = "http://p" })
	if !strings.Contains(out, `prefix: "/team/"`) || !strings.Contains(out, "# big") || !strings.Contains(out, "proxy-url: http://p") {
		t.Fatalf("untouched fields were rewritten:\n%s", out)
	}
}

func TestPatchedSavePayloadParamsWithDottedKeys(t *testing.T) {
	raw := "payload:\n  default:\n    - models:\n        - name: gemini-*\n      params:\n        generationConfig.thinkingConfig.thinkingBudget: 100 # budget\n        keep.me: 1\n"
	out := saveAfterChange(t, raw, func(cfg *Config) {
		cfg.Payload.Default[0].Params["generationConfig.thinkingConfig.thinkingBudget"] = 200
	})
	if !strings.Contains(out, "thinkingBudget: 200") || !strings.Contains(out, "keep.me: 1") || strings.Contains(out, "generationConfig:\n") {
		t.Fatalf("dotted key handled wrongly:\n%s", out)
	}
}

func TestPatchedSaveGroupLevelListEditKeepsUnknownKeysOfOtherEntries(t *testing.T) {
	raw := "config-version: 8\napi-keys:\n  claude:\n    - name: only\n      base-url: https://api.anthropic.com\n      models:\n        - name: m1\n          alias: a1\n          x-note: n1 # note one\n        - name: m2\n          alias: a2\n      keys:\n        - api-key: sk-one\n"
	out := saveAfterChange(t, raw, func(cfg *Config) { cfg.ClaudeKey[0].Models[1].Alias = "a2b" })
	if !strings.Contains(out, "x-note: n1") || !strings.Contains(out, "# note one") || !strings.Contains(out, "alias: a2b") {
		t.Fatalf("an untouched model entry lost data:\n%s", out)
	}
}

func TestPatchedSaveEditsTheKeyLevelOverrideTheServerReads(t *testing.T) {
	raw := "config-version: 8\napi-keys:\n  claude:\n    - name: only\n      base-url: https://api.anthropic.com\n      proxy-url: http://group\n      prefix: grp\n      keys:\n        - api-key: sk-one\n          proxy-url: http://key\n          prefix: keyp\n"
	out := saveAfterChange(t, raw, func(cfg *Config) { cfg.ClaudeKey[0].ProxyURL = "http://new" })
	cfg, err := ParseConfigBytes([]byte(out))
	if err != nil || cfg.ClaudeKey[0].ProxyURL != "http://new" {
		t.Fatalf("edit did not reach the value the server reads: %v\n%s", err, out)
	}
	cleared := saveAfterChange(t, raw, func(cfg *Config) { cfg.ClaudeKey[0].Prefix = "" })
	after, err := ParseConfigBytes([]byte(cleared))
	if err != nil || after.ClaudeKey[0].Prefix != "" {
		t.Fatalf("clearing the prefix had no effect: %v\n%s", err, cleared)
	}
}

func TestPatchedSaveDoesNotFoldCaseOfOrdinaryKeys(t *testing.T) {
	raw := "Debug: true\nport: 8317\n"
	out := saveAfterChange(t, raw, func(cfg *Config) { cfg.Debug = true })
	cfg, err := ParseConfigBytes([]byte(out))
	if err != nil || !cfg.Debug || !strings.Contains(out, "Debug: true") {
		t.Fatalf("unknown key was edited in place or debug lost: %v\n%s", err, out)
	}
}

func TestPatchedSaveRefusesAmbiguousChannelCase(t *testing.T) {
	raw := "oauth-model-alias:\n  Codex:\n    - name: a\n      alias: x\n  CODEX:\n    - name: b\n      alias: y\n"
	cfg, err := ParseConfigBytes([]byte(raw))
	if err != nil || len(cfg.OAuthModelAlias["codex"]) == 0 {
		t.Fatalf("fixture must make the loader merge the case variants: %v", err)
	}
	saveExpectingRefusal(t, raw, func(cfg *Config) { cfg.OAuthModelAlias["codex"] = cfg.OAuthModelAlias["codex"][:1] })
}

func TestPatchedSaveAliasEntriesWithTheSameNameKeepTheirOwnData(t *testing.T) {
	raw := "oauth-model-alias:\n  codex:\n    # first\n    - name: m1\n      alias: a1\n      x-note: one\n    # second\n    - name: m1\n      alias: a2\n      x-note: two\n"
	// Dropping only the second alias must keep the first entry's comment and note on the first entry.
	out := saveAfterChange(t, raw, func(cfg *Config) {
		cfg.OAuthModelAlias["codex"] = cfg.OAuthModelAlias["codex"][:1]
	})
	if !strings.Contains(out, "# first") || !strings.Contains(out, "x-note: one") || !strings.Contains(out, "alias: a1") ||
		strings.Contains(out, "# second") || strings.Contains(out, "x-note: two") || strings.Contains(out, "alias: a2") {
		t.Fatalf("alias entries got mixed up:\n%s", out)
	}
	// Dropping the first keeps the second entry's data.
	out = saveAfterChange(t, raw, func(cfg *Config) {
		cfg.OAuthModelAlias["codex"] = cfg.OAuthModelAlias["codex"][1:]
	})
	if !strings.Contains(out, "# second") || !strings.Contains(out, "x-note: two") || !strings.Contains(out, "alias: a2") ||
		strings.Contains(out, "# first") || strings.Contains(out, "x-note: one") || strings.Contains(out, "alias: a1") {
		t.Fatalf("alias entries got mixed up:\n%s", out)
	}
}

func TestPatchedSaveEditedAliasKeepsItsOwnNoteWhenAnEarlierEntryIsRemoved(t *testing.T) {
	raw := "oauth-model-alias:\n  codex:\n    - name: m1\n      alias: a1\n      x-note: one\n    - name: m2\n      alias: a2\n      x-note: two # keep\n"
	out := saveAfterChange(t, raw, func(cfg *Config) {
		entries := cfg.OAuthModelAlias["codex"][1:]
		entries[0].Alias = "a2b"
		cfg.OAuthModelAlias["codex"] = entries
	})
	if !strings.Contains(out, "x-note: two") || !strings.Contains(out, "# keep") || !strings.Contains(out, "a2b") || strings.Contains(out, "x-note: one") {
		t.Fatalf("edited alias lost or mixed its note:\n%s", out)
	}
}

func TestPatchedSaveRefusesToDeleteAChannelKeptInTwoCases(t *testing.T) {
	raw := "oauth-model-alias:\n  codex:\n    - name: a\n      alias: x\n  Codex:\n    - name: b\n      alias: y\n"
	cfg, err := ParseConfigBytes([]byte(raw))
	if err != nil || len(cfg.OAuthModelAlias["codex"]) == 0 {
		t.Fatalf("fixture must make the loader merge the case variants: %v", err)
	}
	saveExpectingRefusal(t, raw, func(cfg *Config) { delete(cfg.OAuthModelAlias, "codex") })
}

func TestPatchedSaveClearsAKeyOverrideInheritedFromAMultiKeyGroupWithoutRegrouping(t *testing.T) {
	raw := "config-version: 8\napi-keys:\n  claude:\n    # group comment\n    - name: g\n      base-url: https://api.anthropic.com\n      prefix: gp\n      keys:\n        - api-key: k1\n          prefix: p1\n        - api-key: k2\n"
	out := saveAfterChange(t, raw, func(cfg *Config) { cfg.ClaudeKey[0].Prefix = "" })
	cfg, err := ParseConfigBytes([]byte(out))
	if err != nil || cfg.ClaudeKey[0].Prefix != "" || cfg.ClaudeKey[1].Prefix != "gp" {
		t.Fatalf("prefix clearing wrong: %v\n%s", err, out)
	}
	if !strings.Contains(out, "# group comment") || !strings.Contains(out, "name: g\n") {
		t.Fatalf("family was regrouped:\n%s", out)
	}
}

func TestPatchedSaveClearingANonStringKeyOverrideStillSaves(t *testing.T) {
	raw := "config-version: 8\napi-keys:\n  claude:\n    - name: g\n      base-url: https://api.anthropic.com\n      priority: 5\n      keys:\n        - api-key: k1\n          priority: 3\n        - api-key: k2\n"
	out := saveAfterChange(t, raw, func(cfg *Config) { cfg.ClaudeKey[0].Priority = 0 })
	cfg, err := ParseConfigBytes([]byte(out))
	if err != nil || cfg.ClaudeKey[0].Priority != 0 || cfg.ClaudeKey[1].Priority != 5 {
		t.Fatalf("clearing a numeric override failed: %v\n%s", err, out)
	}
}

func TestPatchedSaveEditedAliasEntriesInPlaceKeepPositionalPairing(t *testing.T) {
	raw := "oauth-model-alias:\n  codex:\n    - name: a\n      alias: x\n      x-unknown-a: 1\n    - name: b\n      alias: y\n      x-unknown-b: 2 # belongs to b\n"
	out := saveAfterChange(t, raw, func(cfg *Config) {
		entries := cfg.OAuthModelAlias["codex"]
		entries[0].Name, entries[0].Alias = "b", "z"
		entries[1].Name = "c"
	})
	if strings.Index(out, "x-unknown-a") > strings.Index(out, "name: c") || strings.Index(out, "x-unknown-b") < strings.Index(out, "name: c") || !strings.Contains(out, "x-unknown-a: 1") || !strings.Contains(out, "x-unknown-b: 2 # belongs to b") {
		t.Fatalf("entries swapped their unknown keys:\n%s", out)
	}
}

const threeGeminiKeys = "gemini-api-key:\n  - api-key: \"g-one\" # g1\n    my-knob: 1\n  - api-key: g-two\n    my-knob: 2\n  - api-key: g-three\n"

func TestPatchedSaveIdentityEditAlongsideARemovalKeepsTheOtherEntriesData(t *testing.T) {
	out := saveAfterChange(t, threeGeminiKeys, func(cfg *Config) {
		cfg.GeminiKey[1].APIKey = "x"
		cfg.GeminiKey = cfg.GeminiKey[1:]
	})
	// Which of the two vanished entries was edited is ambiguous, so the edited one may lose
	// its own unknown keys, but the untouched entry must keep everything it had.
	if !strings.Contains(out, "api-key: g-three") || strings.Contains(out, "my-knob: 1") && !strings.Contains(out, "# g1") {
		t.Fatalf("unexpected result:\n%s", out)
	}
}

func TestPatchedSaveIdentityEditAlongsideAnAppendKeepsItsUnknownKeys(t *testing.T) {
	out := saveAfterChange(t, threeGeminiKeys, func(cfg *Config) {
		cfg.GeminiKey[1].APIKey = "g-two-new"
		cfg.GeminiKey = append(cfg.GeminiKey, GeminiKey{APIKey: "g-four"})
	})
	for _, want := range []string{`api-key: "g-one" # g1`, "my-knob: 1", "api-key: g-two-new", "my-knob: 2", "api-key: g-four"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q:\n%s", want, out)
		}
	}
}

func TestPatchedSaveGroupedIdentityEditAlongsideAnAppendKeepsItsUnknownKeys(t *testing.T) {
	raw := "config-version: 8\napi-keys:\n  claude:\n    - name: g\n      base-url: https://api.anthropic.com\n      keys:\n        - api-key: k1\n          my-key-knob: 1 # keep\n        - api-key: k2\n"
	out := saveAfterChange(t, raw, func(cfg *Config) {
		cfg.ClaudeKey[0].APIKey = "k1-new"
		cfg.ClaudeKey = append(cfg.ClaudeKey, ClaudeKey{APIKey: "k3", BaseURL: "https://api.anthropic.com"})
	})
	if !strings.Contains(out, "api-key: k1-new") || !strings.Contains(out, "my-key-knob: 1 # keep") || !strings.Contains(out, "api-key: k3") {
		t.Fatalf("grouped identity edit lost data:\n%s", out)
	}
}

func TestSaveWarnsAboutIgnoredKeysOnlyAfterTheWriteSucceeded(t *testing.T) {
	var warned []string
	SetV8MigrationWarnFunc(func(section, _ string) { warned = append(warned, section) })
	t.Cleanup(func() { SetV8MigrationWarnFunc(nil) })
	file := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(file, []byte("port: 8317\nmy-legacy-extra:\n  a: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(file)
	if err != nil {
		t.Fatal(err)
	}
	warned = nil
	if err = SaveConfigPreserveComments(file, cfg, true); err != nil {
		t.Fatal(err)
	}
	if len(warned) != 1 || warned[0] != "my-legacy-extra" {
		t.Fatalf("expected one warning for the kept key, got %v", warned)
	}
}
