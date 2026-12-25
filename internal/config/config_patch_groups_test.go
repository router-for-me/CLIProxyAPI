package config

import (
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"go.yaml.in/yaml/v4"
)

// Every key carries an unknown key and a comment; a lossless save keeps each
// exactly once, whatever happens to the groups around it.
const groupedFamilyFile = "config-version: 8\napi-keys:\n  claude:\n    # shared endpoint\n    - name: main # group comment\n      base-url: https://api.anthropic.com\n      keys:\n        - api-key: k1 # c1\n          x-note: n1\n        - api-key: k2 # c2\n          x-note: n2\n        - api-key: k3 # c3\n          x-note: n3\n    - name: other\n      base-url: https://other.example\n      keys:\n        - api-key: k4 # c4\n          x-note: n4\n"

func claudeKeyOrder(keys ...int) func(*Config) {
	return func(cfg *Config) {
		original := append([]ClaudeKey(nil), cfg.ClaudeKey...)
		cfg.ClaudeKey = cfg.ClaudeKey[:0]
		for _, k := range keys {
			cfg.ClaudeKey = append(cfg.ClaudeKey, original[k-1])
		}
	}
}

func requireKeyDataKept(t *testing.T, out string, keys ...int) {
	t.Helper()
	for _, k := range keys {
		for _, want := range []string{fmt.Sprintf("# c%d\n", k), fmt.Sprintf("x-note: n%d\n", k)} {
			if strings.Count(out, want) != 1 {
				t.Fatalf("%q should appear exactly once:\n%s", want, out)
			}
		}
	}
	for _, want := range []string{"# shared endpoint", "# group comment", "name: other\n"} {
		if strings.Count(out, want) != 1 {
			t.Fatalf("%q should appear exactly once:\n%s", want, out)
		}
	}
}

func requireClaudeKeys(t *testing.T, out string, want ...string) *Config {
	t.Helper()
	cfg, err := ParseConfigBytes([]byte(out))
	if err != nil {
		t.Fatalf("saved file does not load: %v\n%s", err, out)
	}
	var got []string
	for _, key := range cfg.ClaudeKey {
		got = append(got, key.APIKey+"@"+key.BaseURL)
	}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("effective keys = %v, want %v\n%s", got, want, out)
	}
	return cfg
}

func saveWithoutFallback(t *testing.T, raw string, change func(*Config)) string {
	t.Helper()
	before := spliceFallbackCount.Load()
	out := saveAfterChange(t, raw, change)
	if spliceFallbackCount.Load() != before {
		t.Fatalf("save fell back to re-encoding the whole document:\n%s", out)
	}
	return out
}

const (
	anthropic = "https://api.anthropic.com"
	otherHost = "https://other.example"
	newHost   = "https://new.example"
)

func TestPatchedSaveSplitsAGroupWhenOneKeyChangesItsBaseURLWithoutLosingData(t *testing.T) {
	for name, tc := range map[string]struct {
		index  int
		groups []string
		want   []string
	}{
		"middle": {1, []string{"name: main # group comment\n", "name: main-2\n", "name: main-3\n"}, []string{"k1@" + anthropic, "k2@" + newHost, "k3@" + anthropic, "k4@" + otherHost}},
		"first":  {0, []string{"name: main # group comment\n", "name: main-2\n"}, []string{"k1@" + newHost, "k2@" + anthropic, "k3@" + anthropic, "k4@" + otherHost}},
		"last":   {2, []string{"name: main # group comment\n", "name: main-2\n"}, []string{"k1@" + anthropic, "k2@" + anthropic, "k3@" + newHost, "k4@" + otherHost}},
	} {
		t.Run(name, func(t *testing.T) {
			out := saveWithoutFallback(t, groupedFamilyFile, func(cfg *Config) { cfg.ClaudeKey[tc.index].BaseURL = newHost })
			requireClaudeKeys(t, out, tc.want...)
			requireKeyDataKept(t, out, 1, 2, 3, 4)
			for _, group := range tc.groups {
				if !strings.Contains(out, group) {
					t.Fatalf("missing group %q:\n%s", group, out)
				}
			}
			if strings.Contains(out, "claude-1") {
				t.Fatalf("family was regrouped:\n%s", out)
			}
		})
	}
}

func TestPatchedSaveChangesTheBaseURLOfASingleKeyGroupInPlace(t *testing.T) {
	out := saveWithoutFallback(t, groupedFamilyFile, func(cfg *Config) { cfg.ClaudeKey[3].BaseURL = newHost })
	requireClaudeKeys(t, out, "k1@"+anthropic, "k2@"+anthropic, "k3@"+anthropic, "k4@"+newHost)
	requireKeyDataKept(t, out, 1, 2, 3, 4)
	if strings.Contains(out, "main-2") {
		t.Fatalf("a single-key group was split:\n%s", out)
	}
}

func TestPatchedSaveReordersGroupedKeysKeepingTheirData(t *testing.T) {
	for name, tc := range map[string]struct {
		order []int
		want  []string
		names []string
	}{
		"within a group":     {[]int{3, 1, 2, 4}, []string{"k3@" + anthropic, "k1@" + anthropic, "k2@" + anthropic, "k4@" + otherHost}, []string{"name: main # group comment\n", "name: other\n"}},
		"across groups":      {[]int{1, 4, 2, 3}, []string{"k1@" + anthropic, "k4@" + otherHost, "k2@" + anthropic, "k3@" + anthropic}, []string{"name: main # group comment\n", "name: other\n", "name: main-2\n"}},
		"group order":        {[]int{4, 1, 2, 3}, []string{"k4@" + otherHost, "k1@" + anthropic, "k2@" + anthropic, "k3@" + anthropic}, []string{"name: main # group comment\n", "name: other\n"}},
		"reorder and delete": {[]int{4, 3, 1}, []string{"k4@" + otherHost, "k3@" + anthropic, "k1@" + anthropic}, []string{"name: main # group comment\n", "name: other\n"}},
	} {
		t.Run(name, func(t *testing.T) {
			out := saveWithoutFallback(t, groupedFamilyFile, claudeKeyOrder(tc.order...))
			requireClaudeKeys(t, out, tc.want...)
			for _, k := range tc.order {
				requireKeyDataKept(t, out, k)
			}
			for _, want := range tc.names {
				if !strings.Contains(out, want) {
					t.Fatalf("missing group %q:\n%s", want, out)
				}
			}
			if strings.Contains(out, "claude-1") {
				t.Fatalf("family was regrouped:\n%s", out)
			}
		})
	}
}

func TestPatchedSaveEveryOrderingOfGroupedKeysKeepsEachKeysData(t *testing.T) {
	var permute func(prefix, rest []int)
	count := 0
	permute = func(prefix, rest []int) {
		if len(rest) == 0 {
			count++
			order := append([]int(nil), prefix...)
			out := saveAfterChange(t, groupedFamilyFile, claudeKeyOrder(order...))
			cfg, err := ParseConfigBytes([]byte(out))
			if err != nil {
				t.Fatalf("order %v: %v\n%s", order, err, out)
			}
			for i, k := range order {
				if got := cfg.ClaudeKey[i].APIKey; got != fmt.Sprintf("k%d", k) {
					t.Fatalf("order %v: position %d holds %s\n%s", order, i, got, out)
				}
			}
			requireKeyDataKept(t, out, order...)
			original, _ := ParseConfigBytes([]byte(groupedFamilyFile))
			for i, k := range order {
				if !reflect.DeepEqual(cfg.ClaudeKey[i], original.ClaudeKey[k-1]) {
					t.Fatalf("order %v: key %d changed in the save:\n%+v\n%+v\n%s", order, k, cfg.ClaudeKey[i], original.ClaudeKey[k-1], out)
				}
			}
			return
		}
		for i, k := range rest {
			next := append(append([]int(nil), rest[:i]...), rest[i+1:]...)
			permute(append(prefix, k), next)
		}
	}
	permute(nil, []int{1, 2, 3, 4})
	if count != 24 {
		t.Fatalf("expected 24 orderings, ran %d", count)
	}
}

func TestPatchedSaveReorderEditInsertAndDeleteTogetherKeepEveryEntrysData(t *testing.T) {
	out := saveWithoutFallback(t, groupedFamilyFile, func(cfg *Config) {
		keys := cfg.ClaudeKey
		cfg.ClaudeKey = []ClaudeKey{keys[3], keys[0], {APIKey: "k5", BaseURL: anthropic}, keys[2]}
		cfg.ClaudeKey[1].Prefix = "team"
	})
	cfg := requireClaudeKeys(t, out, "k4@"+otherHost, "k1@"+anthropic, "k5@"+anthropic, "k3@"+anthropic)
	if cfg.ClaudeKey[1].Prefix != "team" {
		t.Fatalf("edit lost:\n%s", out)
	}
	requireKeyDataKept(t, out, 1, 3, 4)
	if strings.Contains(out, "k2") || strings.Contains(out, "n2") {
		t.Fatalf("deleted key left traces:\n%s", out)
	}
}

func TestPatchedSaveKeepsAGroupNameCollisionFree(t *testing.T) {
	raw := strings.Replace(groupedFamilyFile, "name: other", "name: main-2", 1)
	out := saveWithoutFallback(t, raw, func(cfg *Config) { cfg.ClaudeKey[1].BaseURL = newHost })
	requireClaudeKeys(t, out, "k1@"+anthropic, "k2@"+newHost, "k3@"+anthropic, "k4@"+otherHost)
	if strings.Count(out, "name: main-2\n") != 1 || !strings.Contains(out, "name: main-3\n") || !strings.Contains(out, "name: main-4\n") {
		t.Fatalf("split groups reused a name:\n%s", out)
	}
}

func TestPatchedSaveIsolatesAKeyWhoseOverriddenConnectionPoolLosesASubField(t *testing.T) {
	raw := "config-version: 8\napi-keys:\n  claude:\n    - name: g\n      base-url: https://api.anthropic.com\n      connection-pool:\n        idle-conn-timeout: 100s\n        max-idle-conns-per-host: 4\n      keys:\n        - api-key: k1\n          x-note: n1\n          connection-pool:\n            idle-conn-timeout: 50s\n        - api-key: k2\n          x-note: n2\n"
	out := saveWithoutFallback(t, raw, func(cfg *Config) {
		cfg.ClaudeKey[0].ConnectionPool = &ProxyConnectionPoolConfig{IdleConnTimeout: "50s"}
	})
	cfg := requireClaudeKeys(t, out, "k1@"+anthropic, "k2@"+anthropic)
	first, second := cfg.ClaudeKey[0].ConnectionPool, cfg.ClaudeKey[1].ConnectionPool
	if first == nil || first.IdleConnTimeout != "50s" || first.MaxIdleConnsPerHost != nil {
		t.Fatalf("first key pool wrong: %+v\n%s", first, out)
	}
	if second == nil || second.IdleConnTimeout != "100s" || second.MaxIdleConnsPerHost == nil || *second.MaxIdleConnsPerHost != 4 {
		t.Fatalf("sibling pool changed: %+v\n%s", second, out)
	}
	if !strings.Contains(out, "x-note: n1\n") || !strings.Contains(out, "x-note: n2\n") {
		t.Fatalf("unknown keys lost:\n%s", out)
	}
}

func TestPatchedSaveKeepsUnknownKeysInAnOverriddenConnectionPool(t *testing.T) {
	for name, tc := range map[string]struct {
		raw     string
		keys    []string
		unknown []string
	}{
		"key-level pool only": {
			raw:     "config-version: 8\napi-keys:\n  claude:\n    - name: g\n      base-url: https://api.anthropic.com\n      keys:\n        - api-key: k1\n          x-note: n1\n          connection-pool:\n            idle-conn-timeout: 50s\n            x-pool-note: p1\n        - api-key: k2\n          x-note: n2\n",
			keys:    []string{"k1@" + anthropic, "k2@" + anthropic},
			unknown: []string{"x-pool-note: p1"},
		},
		"group and key both have a pool, group of one": {
			raw:     "config-version: 8\napi-keys:\n  claude:\n    - name: g\n      base-url: https://api.anthropic.com\n      connection-pool:\n        idle-conn-timeout: 100s\n        x-group-pool: g1\n      keys:\n        - api-key: k1\n          x-note: n1\n          connection-pool:\n            idle-conn-timeout: 50s\n            x-key-pool: p1\n",
			keys:    []string{"k1@" + anthropic},
			unknown: []string{"x-group-pool: g1", "x-key-pool: p1"},
		},
		"key sits in a shared group": {
			raw:     "config-version: 8\napi-keys:\n  claude:\n    - name: g\n      base-url: https://api.anthropic.com\n      connection-pool:\n        idle-conn-timeout: 100s\n        x-group-pool: g1\n      keys:\n        - api-key: k1\n          x-note: n1\n          connection-pool:\n            idle-conn-timeout: 50s\n            x-key-pool: p1\n        - api-key: k2\n          x-note: n2\n",
			keys:    []string{"k1@" + anthropic, "k2@" + anthropic},
			unknown: []string{"x-group-pool: g1", "x-key-pool: p1"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			out := saveWithoutFallback(t, tc.raw, func(cfg *Config) {
				cfg.ClaudeKey[0].ConnectionPool.IdleConnTimeout = "60s"
			})
			requireClaudeKeys(t, out, tc.keys...)
			for _, line := range tc.unknown {
				if !strings.Contains(out, line) {
					t.Fatalf("unknown key %q lost:\n%s", line, out)
				}
			}
		})
	}
}

func TestPatchedSaveClearingAnInheritedMaxIdleConnsStillLoadsAsCleared(t *testing.T) {
	raw := "config-version: 8\napi-keys:\n  claude:\n    - name: g\n      base-url: https://api.anthropic.com\n      connection-pool:\n        idle-conn-timeout: 100s\n        max-idle-conns-per-host: 4\n        x-group-pool: g1\n      keys:\n        - api-key: k1\n          x-note: n1\n          connection-pool:\n            idle-conn-timeout: 50s\n        - api-key: k2\n          x-note: n2\n"
	out := saveWithoutFallback(t, raw, func(cfg *Config) {
		cfg.ClaudeKey[0].ConnectionPool = &ProxyConnectionPoolConfig{IdleConnTimeout: "60s"}
	})
	cfg := requireClaudeKeys(t, out, "k1@"+anthropic, "k2@"+anthropic)
	first := cfg.ClaudeKey[0].ConnectionPool
	if first == nil || first.IdleConnTimeout != "60s" || first.MaxIdleConnsPerHost != nil {
		t.Fatalf("cleared max-idle-conns-per-host did not load as cleared: %+v\n%s", first, out)
	}
}

func TestPatchedSaveRemovingAnInheritedListFromOneKeyIsolatesThatKey(t *testing.T) {
	raw := "config-version: 8\napi-keys:\n  claude:\n    - name: g\n      base-url: https://api.anthropic.com\n      excluded-models: [m1]\n      keys:\n        - api-key: k1\n          x-note: n1\n        - api-key: k2\n          x-note: n2\n"
	out := saveWithoutFallback(t, raw, func(cfg *Config) { cfg.ClaudeKey[0].ExcludedModels = nil })
	cfg := requireClaudeKeys(t, out, "k1@"+anthropic, "k2@"+anthropic)
	if len(cfg.ClaudeKey[0].ExcludedModels) != 0 || len(cfg.ClaudeKey[1].ExcludedModels) != 1 {
		t.Fatalf("exclusions wrong: %v / %v\n%s", cfg.ClaudeKey[0].ExcludedModels, cfg.ClaudeKey[1].ExcludedModels, out)
	}
	if !strings.Contains(out, "x-note: n1\n") || !strings.Contains(out, "x-note: n2\n") {
		t.Fatalf("unknown keys lost:\n%s", out)
	}
}

func TestPatchedSaveReordersOpenAICompatibilityGroupsKeepingTheirData(t *testing.T) {
	raw := "config-version: 8\napi-keys:\n  openai-compatibility:\n    # first provider\n    - name: alpha\n      base-url: https://alpha.example\n      x-note: a\n      keys:\n        - api-key: a1\n    - name: beta # second provider\n      base-url: https://beta.example\n      x-note: b\n      keys:\n        - api-key: b1\n"
	out := saveWithoutFallback(t, raw, func(cfg *Config) {
		cfg.OpenAICompatibility[0], cfg.OpenAICompatibility[1] = cfg.OpenAICompatibility[1], cfg.OpenAICompatibility[0]
	})
	cfg, err := ParseConfigBytes([]byte(out))
	if err != nil || len(cfg.OpenAICompatibility) != 2 || cfg.OpenAICompatibility[0].Name != "beta" || cfg.OpenAICompatibility[1].Name != "alpha" {
		t.Fatalf("order not applied: %v\n%s", err, out)
	}
	for _, want := range []string{"# first provider", "# second provider", "x-note: a\n", "x-note: b\n"} {
		if strings.Count(out, want) != 1 {
			t.Fatalf("%q should appear exactly once:\n%s", want, out)
		}
	}
}

func TestPatchedSaveRefusesAGroupedFamilyHoldingCredentialsTheLoaderDropped(t *testing.T) {
	raw := "config-version: 8\napi-keys:\n  gemini:\n    - name: g\n      base-url: https://generativelanguage.googleapis.com\n      keys:\n        - api-key: g1\n        - api-key: g1\n        - api-key: g2\n"
	saveExpectingRefusal(t, raw, func(cfg *Config) { cfg.GeminiKey[0].Prefix = "x" })
}

func TestPatchedSaveKeepsAnEmptyGroupWhileRearrangingTheFamily(t *testing.T) {
	raw := strings.Replace(groupedFamilyFile, "    - name: other\n", "    - name: empty\n      base-url: https://empty.example\n      keys: []\n    - name: other\n", 1)
	out := saveAfterChange(t, raw, func(cfg *Config) { cfg.ClaudeKey[1].BaseURL = newHost })
	requireClaudeKeys(t, out, "k1@"+anthropic, "k2@"+newHost, "k3@"+anthropic, "k4@"+otherHost)
	if !strings.Contains(out, "name: empty\n") {
		t.Fatalf("empty group dropped:\n%s", out)
	}
}

func TestPatchedSaveDeletingOneOfTwoIdenticalEntriesKeepsTheEntryInListOrder(t *testing.T) {
	raw := "payload:\n  override:\n    - models:\n        - name: m1\n      params:\n        a: 1\n      my-note: x # rule X\n    - models:\n        - name: m2\n      params:\n        a: 2\n      my-note: a1 # rule A1\n    - models:\n        - name: m3\n      params:\n        a: 3\n      my-note: y # rule Y\n    - models:\n        - name: m2\n      params:\n        a: 2\n      my-note: a2 # rule A2\n"
	out := saveAfterChange(t, raw, func(cfg *Config) {
		rules := cfg.Payload.Override
		cfg.Payload.Override = []PayloadRule{rules[0], rules[2], rules[3]}
	})
	// Rules A1 and A2 load identically; the entry that kept its place after Y is A2.
	for _, want := range []string{"# rule X", "# rule Y", "# rule A2"} {
		if strings.Count(out, want) != 1 {
			t.Fatalf("%q should appear exactly once:\n%s", want, out)
		}
	}
	if strings.Contains(out, "# rule A1") {
		t.Fatalf("the wrong identical entry survived:\n%s", out)
	}
}

func TestPairGroupedEntriesKeepsIdenticalEntriesInListOrder(t *testing.T) {
	parse := func(text string) []*yaml.Node {
		var doc yaml.Node
		if err := yaml.Unmarshal([]byte(text), &doc); err != nil {
			t.Fatal(err)
		}
		return doc.Content[0].Content
	}
	before := parse("[{api-key: x}, {api-key: a}, {api-key: y}, {api-key: a}]")
	after := parse("[{api-key: x}, {api-key: y}, {api-key: a}]")
	pair, _ := pairEntries(before, after)
	if fmt.Sprint(pair) != "[0 2 3]" {
		t.Fatalf("pair = %v, want [0 2 3]", pair)
	}
}

func TestPatchedSaveWithListInsertsAndDeletesKeepsBOMAndCRLF(t *testing.T) {
	raw := "\ufeff# head\r\nport: 8317\r\n\r\ngemini-api-key:\r\n  - api-key: g1 # c1\r\n    my-knob: 1\r\n  - api-key: g2\r\n    my-knob: 2\r\n"
	out := saveAfterChange(t, raw, func(cfg *Config) {
		cfg.GeminiKey = []GeminiKey{cfg.GeminiKey[1], {APIKey: "g3"}}
		cfg.Debug = true
	})
	if !strings.HasPrefix(out, "\ufeff# head\r\n") {
		t.Fatalf("BOM or header lost: %q", out)
	}
	if strings.Contains(strings.ReplaceAll(out, "\r\n", ""), "\n") {
		t.Fatalf("a bare LF was written: %q", out)
	}
	for _, want := range []string{"my-knob: 2", "api-key: g3", "debug: true"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q: %q", want, out)
		}
	}
	if strings.Contains(out, "g1") || strings.Contains(out, "my-knob: 1") {
		t.Fatalf("deleted entry left traces: %q", out)
	}
}

const sharedSettingsFile = "config-version: 8\napi-keys:\n  claude:\n    - name: g\n      base-url: https://api.anthropic.com\n      proxy-url: http://proxy.example\n      models:\n        - name: m1\n          alias: a1\n      connection-pool:\n        idle-conn-timeout: 100s\n        max-idle-conns-per-host: 4\n      keys:\n        - api-key: k1 # c1\n          x-note: n1\n        - api-key: k2 # c2\n          x-note: n2\n"

func requireSavedKeysEqual(t *testing.T, out string, saved []ClaudeKey) {
	t.Helper()
	cfg, err := ParseConfigBytes([]byte(out))
	if err != nil {
		t.Fatalf("saved file does not load: %v\n%s", err, out)
	}
	// Marshaled, so a nil and an empty list (the same setting) compare equal.
	got, errGot := yaml.Marshal(cfg.ClaudeKey)
	want, errWant := yaml.Marshal(saved)
	if errGot != nil || errWant != nil || string(got) != string(want) {
		t.Fatalf("file does not load back as saved:\n got %s\nwant %s\n%s", got, want, out)
	}
	if strings.Count(out, "# c1") != 1 || strings.Count(out, "x-note: n1") != 1 || strings.Count(out, "x-note: n2") != 1 {
		t.Fatalf("comments or unknown keys lost:\n%s", out)
	}
}

func TestPatchedSaveSharedGroupSettingChangesReachTheFileAndOnlyThatKey(t *testing.T) {
	two := 2
	for name, change := range map[string]func(key *ClaudeKey){
		"clear the proxy":        func(key *ClaudeKey) { key.ProxyURL = "" },
		"clear the models":       func(key *ClaudeKey) { key.Models = nil },
		"pool without own block": func(key *ClaudeKey) { key.ConnectionPool = &ProxyConnectionPoolConfig{IdleConnTimeout: "30s"} },
		"pool opt out":           func(key *ClaudeKey) { key.ConnectionPool = &ProxyConnectionPoolConfig{Enabled: new(bool)} },
		"pool sub-field dropped": func(key *ClaudeKey) { key.ConnectionPool = &ProxyConnectionPoolConfig{IdleConnTimeout: "100s"} },
		"pool sub-field changed": func(key *ClaudeKey) {
			key.ConnectionPool = &ProxyConnectionPoolConfig{IdleConnTimeout: "100s", MaxIdleConnsPerHost: &two}
		},
	} {
		t.Run(name, func(t *testing.T) {
			var saved []ClaudeKey
			out := saveWithoutFallback(t, sharedSettingsFile, func(cfg *Config) {
				change(&cfg.ClaudeKey[0])
				saved = append([]ClaudeKey(nil), cfg.ClaudeKey...)
			})
			requireSavedKeysEqual(t, out, saved)
			cfg, _ := ParseConfigBytes([]byte(sharedSettingsFile))
			if !reflect.DeepEqual(saved[1], cfg.ClaudeKey[1]) {
				t.Fatalf("the sibling key changed")
			}
		})
	}
}

func TestPatchedSaveMovingEveryKeyOfAGroupToTheSameBaseURLEditsTheGroup(t *testing.T) {
	var saved []ClaudeKey
	out := saveWithoutFallback(t, strings.ReplaceAll(groupedFamilyFile, "# c", "# c"), func(cfg *Config) {
		for i := 0; i < 3; i++ {
			cfg.ClaudeKey[i].BaseURL = newHost
		}
		saved = append([]ClaudeKey(nil), cfg.ClaudeKey...)
	})
	requireClaudeKeys(t, out, "k1@"+newHost, "k2@"+newHost, "k3@"+newHost, "k4@"+otherHost)
	requireKeyDataKept(t, out, 1, 2, 3, 4)
	if strings.Contains(out, "main-2") || strings.Count(out, "base-url: "+newHost) != 1 {
		t.Fatalf("the group was fragmented instead of edited:\n%s", out)
	}
	requireSavedKeysEqual(t, out, saved)
}

func TestPatchedSaveInsertsIntoTheMiddleOfAGroupWithDifferentSharedFields(t *testing.T) {
	out := saveWithoutFallback(t, groupedFamilyFile, func(cfg *Config) {
		keys := cfg.ClaudeKey
		cfg.ClaudeKey = []ClaudeKey{keys[0], {APIKey: "k9", BaseURL: newHost, Prefix: "p"}, keys[1], keys[2], keys[3]}
	})
	cfg := requireClaudeKeys(t, out, "k1@"+anthropic, "k9@"+newHost, "k2@"+anthropic, "k3@"+anthropic, "k4@"+otherHost)
	if cfg.ClaudeKey[1].Prefix != "p" || cfg.ClaudeKey[2].Prefix != "" {
		t.Fatalf("shared fields leaked between groups:\n%s", out)
	}
	requireKeyDataKept(t, out, 1, 2, 3, 4)
}

func TestPatchedSaveReordersAFamilyWhoseKeysAreWrittenInFlowStyle(t *testing.T) {
	raw := "config-version: 8\napi-keys:\n  claude:\n    - name: g # group comment\n      base-url: https://api.anthropic.com\n      keys: [{api-key: k1, x-note: n1}, {api-key: k2, x-note: n2}]\n"
	out := saveAfterChange(t, raw, claudeKeyOrder(2, 1))
	cfg, err := ParseConfigBytes([]byte(out))
	if err != nil || len(cfg.ClaudeKey) != 2 || cfg.ClaudeKey[0].APIKey != "k2" {
		t.Fatalf("order not applied: %v\n%s", err, out)
	}
	if !strings.Contains(out, "x-note: n1") || !strings.Contains(out, "x-note: n2") || !strings.Contains(out, "# group comment") {
		t.Fatalf("data lost:\n%s", out)
	}
}

func TestMigratingSaveOfACRLFFileKeepsTheBannerAboveTheFirstKey(t *testing.T) {
	for name, prefix := range map[string]string{"crlf": "", "crlf with BOM": "\ufeff"} {
		t.Run(name, func(t *testing.T) {
			raw := prefix + "# banner\r\nport: 8317\r\nmy-unknown: 1\r\n"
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
			if !strings.Contains(string(out), "# banner\r\n") || !strings.Contains(string(out), "my-unknown: 1") {
				t.Fatalf("migration lost the banner or an unknown key: %q", out)
			}
		})
	}
}

func TestPatchedSaveWritesAnExplicitConnectionPoolOptOut(t *testing.T) {
	out := saveAfterChange(t, "claude-api-key:\n  - api-key: k1\n", func(cfg *Config) {
		cfg.ClaudeKey[0].ConnectionPool = &ProxyConnectionPoolConfig{Enabled: new(bool)}
	})
	cfg, err := ParseConfigBytes([]byte(out))
	if err != nil || cfg.ClaudeKey[0].ConnectionPool == nil || cfg.ClaudeKey[0].ConnectionPool.Enabled == nil || *cfg.ClaudeKey[0].ConnectionPool.Enabled {
		t.Fatalf("opt-out not saved: %v\n%s", err, out)
	}
}

func marshaled(t *testing.T, value any) string {
	t.Helper()
	out, err := yaml.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func TestPatchedSaveWritesConnectionPoolSettingsThatLookLikeDefaults(t *testing.T) {
	zero := 0
	for name, tc := range map[string]struct {
		raw  string
		pool *ProxyConnectionPoolConfig
	}{
		"empty block in a shared group":     {sharedSettingsFile, &ProxyConnectionPoolConfig{}},
		"zero idle conns in a shared group": {sharedSettingsFile, &ProxyConnectionPoolConfig{IdleConnTimeout: "100s", MaxIdleConnsPerHost: &zero}},
		"empty block in a flat list":        {"claude-api-key:\n  - api-key: k1 # c1\n    x-note: n1\n  - api-key: k2\n    x-note: n2\n", &ProxyConnectionPoolConfig{}},
		"zero idle conns in a flat list":    {"claude-api-key:\n  - api-key: k1 # c1\n    x-note: n1\n  - api-key: k2\n    x-note: n2\n", &ProxyConnectionPoolConfig{MaxIdleConnsPerHost: &zero}},
	} {
		t.Run(name, func(t *testing.T) {
			var saved []ClaudeKey
			out := saveAfterChange(t, tc.raw, func(cfg *Config) {
				cfg.ClaudeKey[0].ConnectionPool = tc.pool
				saved = append([]ClaudeKey(nil), cfg.ClaudeKey...)
			})
			requireSavedKeysEqual(t, out, saved)
		})
	}
}

func TestPatchedSaveWritesAnOpenAICompatibilityEntryPoolOptOutAndKeylessProviders(t *testing.T) {
	for name, raw := range map[string]string{
		"legacy": "openai-compatibility:\n  - name: o1\n    base-url: https://o1.example\n    x-note: kept\n    api-key-entries:\n      - api-key: a1\n",
		"v8":     "config-version: 8\napi-keys:\n  openai-compatibility:\n    - name: o1\n      base-url: https://o1.example\n      x-note: kept\n      keys:\n        - api-key: a1\n",
	} {
		t.Run(name, func(t *testing.T) {
			out := saveAfterChange(t, raw, func(cfg *Config) {
				cfg.OpenAICompatibility[0].APIKeyEntries[0].ConnectionPool = &ProxyConnectionPoolConfig{Enabled: new(bool)}
			})
			cfg, err := ParseConfigBytes([]byte(out))
			pool := (*ProxyConnectionPoolConfig)(nil)
			if err == nil && len(cfg.OpenAICompatibility) == 1 && len(cfg.OpenAICompatibility[0].APIKeyEntries) == 1 {
				pool = cfg.OpenAICompatibility[0].APIKeyEntries[0].ConnectionPool
			}
			if pool == nil || pool.Enabled == nil || *pool.Enabled || !strings.Contains(out, "x-note: kept") {
				t.Fatalf("entry pool opt-out not saved: %v\n%s", err, out)
			}

			out = saveAfterChange(t, raw, func(cfg *Config) { cfg.OpenAICompatibility[0].APIKeyEntries = nil })
			cfg, err = ParseConfigBytes([]byte(out))
			if err != nil || len(cfg.OpenAICompatibility) != 1 || len(cfg.OpenAICompatibility[0].APIKeyEntries) != 0 || !strings.Contains(out, "x-note: kept") {
				t.Fatalf("keyless provider not saved: %v\n%s", err, out)
			}
		})
	}
}

func TestPatchedSaveAcceptsAnUnsanitizedInMemoryCredentialList(t *testing.T) {
	raw := "config-version: 8\napi-keys:\n  claude:\n    - name: g\n      base-url: https://api.anthropic.com\n      keys:\n        - api-key: k1 # c1\n          x-note: n1\n"
	out := saveAfterChange(t, raw, func(cfg *Config) {
		cfg.ClaudeKey[0].Prefix = "/team/"
		cfg.ClaudeKey[0].ExcludedModels = []string{"X1", " x2 "}
		cfg.ClaudeKey[0].Headers = map[string]string{" X-A ": " v "}
	})
	cfg, err := ParseConfigBytes([]byte(out))
	if err != nil || cfg.ClaudeKey[0].Prefix != "team" || len(cfg.ClaudeKey[0].ExcludedModels) != 2 {
		t.Fatalf("unsanitized list not saved: %v\n%s", err, out)
	}
	if !strings.Contains(out, "# c1") || !strings.Contains(out, "x-note: n1") {
		t.Fatalf("data lost:\n%s", out)
	}
}

func TestPatchedSaveClearsASharedSettingOnOneKeyInEveryFamily(t *testing.T) {
	for name, tc := range map[string]struct {
		raw   string
		clear func(cfg *Config)
		check func(cfg *Config) bool
	}{
		"gemini": {
			"config-version: 8\napi-keys:\n  gemini:\n    - name: g\n      base-url: https://generativelanguage.googleapis.com\n      proxy-url: http://proxy.example\n      keys:\n        - api-key: g1 # c1\n          x-note: n1\n        - api-key: g2\n          x-note: n2\n",
			func(cfg *Config) { cfg.GeminiKey[0].ProxyURL = "" },
			func(cfg *Config) bool { return cfg.GeminiKey[0].ProxyURL == "" && cfg.GeminiKey[1].ProxyURL != "" },
		},
		"codex": {
			"config-version: 8\napi-keys:\n  codex:\n    - name: g\n      base-url: https://codex.example\n      proxy-url: http://proxy.example\n      keys:\n        - api-key: c1 # c1\n          x-note: n1\n        - api-key: c2\n          x-note: n2\n",
			func(cfg *Config) { cfg.CodexKey[0].ProxyURL = "" },
			func(cfg *Config) bool { return cfg.CodexKey[0].ProxyURL == "" && cfg.CodexKey[1].ProxyURL != "" },
		},
	} {
		t.Run(name, func(t *testing.T) {
			out := saveAfterChange(t, tc.raw, tc.clear)
			cfg, err := ParseConfigBytes([]byte(out))
			if err != nil || !tc.check(cfg) {
				t.Fatalf("clearing did not reach the file only for the first key: %v\n%s", err, out)
			}
			if !strings.Contains(out, "x-note: n1") || !strings.Contains(out, "x-note: n2") || !strings.Contains(out, "# c1") {
				t.Fatalf("data lost:\n%s", out)
			}
		})
	}
}

func TestPatchedSaveMovedListItemsAndMigratedKeysLeaveEachCommentOnce(t *testing.T) {
	t.Run("reordered flat list with a foot comment and an odd head comment", func(t *testing.T) {
		raw := "gemini-api-key:\n  - api-key: g1\n    # foot g1\n      # odd head g2\n  - api-key: g2\n  - api-key: g3 # inline g3\n"
		out := saveAfterChange(t, raw, func(cfg *Config) {
			cfg.GeminiKey[0], cfg.GeminiKey[2] = cfg.GeminiKey[2], cfg.GeminiKey[0]
		})
		for _, want := range []string{"# foot g1", "# odd head g2", "# inline g3"} {
			if strings.Count(out, want) != 1 {
				t.Fatalf("%q should appear exactly once:\n%s", want, out)
			}
		}
		if cfg, err := ParseConfigBytes([]byte(out)); err != nil || cfg.GeminiKey[0].APIKey != "g3" {
			t.Fatalf("order not applied: %v\n%s", err, out)
		}
	})
	for name, newline := range map[string]string{"lf": "\n", "crlf": "\r\n"} {
		t.Run("migration "+name, func(t *testing.T) {
			raw := strings.ReplaceAll("port: 8317\n# about port foot\n\ndebug: true\n# about debug\n   # odd indented\nmy-unknown: 1\n", "\n", newline)
			file := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(file, []byte(raw), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadConfig(file)
			if err != nil {
				t.Fatal(err)
			}
			cfg.Debug = false
			if err = SaveConfigPreserveComments(file, cfg, true); err != nil {
				t.Fatal(err)
			}
			data, _ := os.ReadFile(file)
			out := string(data)
			for _, want := range []string{"# about port foot", "# about debug", "# odd indented", "my-unknown: 1"} {
				if strings.Count(out, want) != 1 {
					t.Fatalf("%q should appear exactly once:\n%s", want, out)
				}
			}
		})
	}
}

func TestMigrationKeepsCommentsOfALegacyCredentialList(t *testing.T) {
	raw := "port: 8317\n# about claude keys\nclaude-api-key:\n  - api-key: k1 # c1\n    # about the url\n    base-url: https://api.anthropic.com\n    x-note: n1\n"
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
	data, _ := os.ReadFile(file)
	for _, want := range []string{"# about claude keys", "# about the url", "# c1", "x-note: n1"} {
		if strings.Count(string(data), want) != 1 {
			t.Fatalf("%q should appear exactly once:\n%s", want, data)
		}
	}
}

func TestPatchedSaveStoresOnlyWhatTheLoaderKeepsOfAHandBuiltCredentialList(t *testing.T) {
	raw := "gemini-api-key:\n  - api-key: g1\n    models:\n      - name: m\n        alias: a\n"
	out := saveAfterChange(t, raw, func(cfg *Config) {
		cfg.GeminiKey = append(cfg.GeminiKey, cfg.GeminiKey[0], GeminiKey{APIKey: "  g2  "})
	})
	if strings.Count(out, "api-key: g1") != 1 || !strings.Contains(out, "api-key: g2\n") {
		t.Fatalf("an entry the loader drops was written, or a key was left untrimmed:\n%s", out)
	}
	again := saveAfterChange(t, out, func(cfg *Config) { cfg.GeminiKey[1].Prefix = "p2" })
	if cfg, err := ParseConfigBytes([]byte(again)); err != nil || cfg.GeminiKey[1].Prefix != "p2" {
		t.Fatalf("a later edit of the family failed: %v\n%s", err, again)
	}
}

func TestPatchedSaveWritesAnEmptyModelThinkingBlock(t *testing.T) {
	raw := "claude-api-key:\n  - api-key: k1\n    models:\n      - name: m\n        alias: a\n"
	out := saveAfterChange(t, raw, func(cfg *Config) {
		cfg.ClaudeKey[0].Models[0].Thinking = &registry.ThinkingSupport{}
	})
	cfg, err := ParseConfigBytes([]byte(out))
	if err != nil || cfg.ClaudeKey[0].Models[0].Thinking == nil {
		t.Fatalf("empty thinking block dropped: %v\n%s", err, out)
	}
}

func TestPatchedSaveClearsACodexModeOverrideInASharedGroup(t *testing.T) {
	raw := "config-version: 8\napi-keys:\n  codex:\n    - name: g\n      base-url: https://codex.example\n      disable-image-generation: true\n      keys:\n        - api-key: c1 # c1\n          x-note: n1\n          disable-image-generation: chat\n        - api-key: c2\n          x-note: n2\n"
	out := saveAfterChange(t, raw, func(cfg *Config) { cfg.CodexKey[0].DisableImageGeneration = nil })
	cfg, err := ParseConfigBytes([]byte(out))
	if err != nil || cfg.CodexKey[0].DisableImageGeneration != nil || cfg.CodexKey[1].DisableImageGeneration == nil {
		t.Fatalf("override not cleared for the first key only: %v\n%s", err, out)
	}
	if !strings.Contains(out, "x-note: n1") || !strings.Contains(out, "x-note: n2") || !strings.Contains(out, "# c1") {
		t.Fatalf("data lost:\n%s", out)
	}
}

func TestPatchedSaveTreatsANullKeyOverrideAsInherited(t *testing.T) {
	raw := "config-version: 8\napi-keys:\n  claude:\n    - name: g\n      base-url: https://api.anthropic.com\n      connection-pool:\n        idle-conn-timeout: 100s\n      keys:\n        - api-key: k1\n          x-note: n1\n          connection-pool: null\n        - api-key: k2\n"
	out := saveAfterChange(t, raw, func(cfg *Config) {
		cfg.ClaudeKey[0].ConnectionPool = &ProxyConnectionPoolConfig{IdleConnTimeout: "30s"}
	})
	cfg, err := ParseConfigBytes([]byte(out))
	if err != nil || cfg.ClaudeKey[0].ConnectionPool == nil || cfg.ClaudeKey[0].ConnectionPool.IdleConnTimeout != "30s" || cfg.ClaudeKey[1].ConnectionPool.IdleConnTimeout != "100s" || !strings.Contains(out, "x-note: n1") {
		t.Fatalf("pool edit with a null override failed: %v\n%s", err, out)
	}
}

func TestPatchedSaveRandomEditsOfAGroupedFamilyRoundTrip(t *testing.T) {
	hosts := []string{anthropic, otherHost, newHost}
	prefixes := []string{"", "p1", "p2"}
	rng := rand.New(rand.NewSource(7))
	for seed := 0; seed < 300; seed++ {
		var saved []ClaudeKey
		var kept []string
		out := saveAfterChange(t, groupedFamilyFile, func(cfg *Config) {
			keys := append([]ClaudeKey(nil), cfg.ClaudeKey...)
			rng.Shuffle(len(keys), func(i, j int) { keys[i], keys[j] = keys[j], keys[i] })
			keys = keys[:1+rng.Intn(len(keys))]
			for i := range keys {
				switch rng.Intn(6) {
				case 0:
					keys[i].BaseURL = hosts[rng.Intn(len(hosts))]
				case 1:
					keys[i].Prefix = prefixes[rng.Intn(len(prefixes))]
				case 2:
					keys[i].ConnectionPool = []*ProxyConnectionPoolConfig{nil, {}, {Enabled: new(bool)}, {IdleConnTimeout: "30s"}}[rng.Intn(4)]
				case 3:
					keys[i].ProxyURL = []string{"", "http://proxy.example"}[rng.Intn(2)]
				}
				kept = append(kept, strings.TrimPrefix(keys[i].APIKey, "k"))
			}
			cfg.ClaudeKey = keys
			saved = append([]ClaudeKey(nil), keys...)
		})
		cfg, err := ParseConfigBytes([]byte(out))
		if err != nil {
			t.Fatalf("seed %d: %v\n%s", seed, err, out)
		}
		if got, want := marshaled(t, cfg.ClaudeKey), marshaled(t, saved); got != want {
			t.Fatalf("seed %d: file does not load back as saved:\n got %s\nwant %s\n%s", seed, got, want, out)
		}
		for k := 1; k <= 4; k++ {
			want := 0
			for _, n := range kept {
				if n == fmt.Sprint(k) {
					want = 1
				}
			}
			if strings.Count(out, fmt.Sprintf("# c%d\n", k)) != want || strings.Count(out, fmt.Sprintf("x-note: n%d\n", k)) != want {
				t.Fatalf("seed %d: key %d comment or unknown key count != %d\n%s", seed, k, want, out)
			}
		}
	}
}

func commentLines(text string) map[string]int {
	counts := map[string]int{}
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			counts[trimmed]++
		}
		if i := strings.Index(line, " # "); i > 0 && !strings.HasPrefix(trimmed, "#") {
			counts[strings.TrimSpace(line[i+1:])]++
		}
	}
	return counts
}

func requireSameComments(t *testing.T, base, out string) {
	t.Helper()
	want, got := commentLines(base), commentLines(out)
	for comment, count := range want {
		if got[comment] != count {
			t.Fatalf("comment %q appears %d times, want %d:\n%s", comment, got[comment], count, out)
		}
	}
	for comment, count := range got {
		if want[comment] != count {
			t.Fatalf("comment %q appears %d times, want %d:\n%s", comment, count, want[comment], out)
		}
	}
}

func TestPatchedSaveKeepsEveryCommentExactlyOnceWhenNodesMove(t *testing.T) {
	const flat = "gemini-api-key:\n  - api-key: \"g1\" # i1\n      #\n    models:\n      - name: m\n        alias: a\n      # after m\n\n    # f1\n\n    # f2\n  - api-key: \"g2\"\n    # deep g2\n\n  # block head\n\n  - api-key: \"g3\"\n  # - api-key: \"older\"\ndebug: false\n"
	reorder := func(cfg *Config) { cfg.GeminiKey[0], cfg.GeminiKey[1] = cfg.GeminiKey[1], cfg.GeminiKey[0] }
	for name, tc := range map[string]struct {
		base    string
		change  func(*Config)
		migrate bool
	}{
		"flat reorder":   {flat, reorder, false},
		"flat reverse":   {flat, func(cfg *Config) { cfg.GeminiKey[0], cfg.GeminiKey[2] = cfg.GeminiKey[2], cfg.GeminiKey[0] }, false},
		"flat migration": {flat, func(cfg *Config) { cfg.Debug = true }, true},
		"grouped reorder": {"config-version: 8\napi-keys:\n  claude:\n    - name: ga # ga\n      base-url: https://api.anthropic.com\n      keys:\n        - api-key: k1\n\n        # about k2\n\n        - api-key: k2\n          models:\n            - name: m\n              alias: a\n          # after m\n    - name: gb\n      base-url: https://other.example\n      keys:\n        - api-key: k3\n        - api-key: k4\n", func(cfg *Config) {
			cfg.ClaudeKey[0], cfg.ClaudeKey[2] = cfg.ClaudeKey[2], cfg.ClaudeKey[0]
		}, false},
	} {
		for _, newline := range []string{"\n", "\r\n"} {
			label := name + " lf"
			if newline != "\n" {
				label = name + " crlf"
			}
			t.Run(label, func(t *testing.T) {
				base := strings.ReplaceAll(tc.base, "\n", newline)
				file := filepath.Join(t.TempDir(), "config.yaml")
				if err := os.WriteFile(file, []byte(base), 0o600); err != nil {
					t.Fatal(err)
				}
				cfg, err := LoadConfig(file)
				if err != nil {
					t.Fatal(err)
				}
				tc.change(cfg)
				if err = SaveConfigPreserveComments(file, cfg, tc.migrate); err != nil {
					t.Fatal(err)
				}
				data, _ := os.ReadFile(file)
				requireSameComments(t, base, string(data))
			})
		}
	}
}

func TestPatchedSaveKeepsATwoLineCommentBlockWhenTheKeyAboveItIsRemoved(t *testing.T) {
	for _, newline := range []string{"\n", "\r\n"} {
		base := strings.ReplaceAll("gemini-api-key:\n  - api-key: g1\n    prefix: p\n    # line a\n    # line b\n    base-url: https://x.example\n", "\n", newline)
		file := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(file, []byte(base), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := LoadConfig(file)
		if err != nil {
			t.Fatal(err)
		}
		cfg.GeminiKey[0].Prefix = ""
		if err = SaveConfigPreserveComments(file, cfg); err != nil {
			t.Fatal(err)
		}
		data, _ := os.ReadFile(file)
		out := string(data)
		if strings.Count(out, "# line a") != 1 || strings.Count(out, "# line b") != 1 {
			t.Fatalf("comment block split (%q):\n%s", newline, out)
		}
	}
}

func TestMigrationKeepsEveryCommentOfAFileWithALegacyRootAPIKeysList(t *testing.T) {
	const legacy = "api-keys:\n  # client key head\n  - sk-1 # sk inline\n  # trailing old\n# about gemini\ngemini-api-key: # gemini inline\n  # g head\n  - api-key: g1 # gi\ndebug: false\nopenai-compatibility:\n  - name: o1\n    base-url: https://o1.example\n    # about entries\n    api-key-entries:\n      - api-key: a1 # ai\n"
	for name, prefix := range map[string]string{"": "", "bom ": "\ufeff"} {
		for _, newline := range []string{"\n", "\r\n"} {
			label := name + "lf"
			if newline != "\n" {
				label = name + "crlf"
			}
			t.Run(label, func(t *testing.T) {
				base := prefix + strings.ReplaceAll(legacy, "\n", newline)
				file := filepath.Join(t.TempDir(), "config.yaml")
				if err := os.WriteFile(file, []byte(base), 0o600); err != nil {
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
				data, _ := os.ReadFile(file)
				requireSameComments(t, base, string(data))
			})
		}
	}
}

func TestSpliceMovedItemsOfARequestBuiltListKeepTheFilesComments(t *testing.T) {
	base := "gemini-api-key:\n  # head g1\n  - api-key: g1 # i1\n    models:\n      - name: m\n        alias: a\n    # after models\n  # head g2\n  - api-key: g2 # i2\n  - api-key: g3\n"
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(base), &doc); err != nil {
		t.Fatal(err)
	}
	var request yaml.Node
	if err := yaml.Unmarshal([]byte(base), &request); err != nil {
		t.Fatal(err)
	}
	stripNodeComments(&request)
	ClearConfigNodePositions(&request)
	list := yamlPath(request.Content[0], "gemini-api-key")
	list.Content[0], list.Content[2] = list.Content[2], list.Content[0]
	before := spliceFallbackCount.Load()
	out, err := renderConfigDocument([]byte(base), &request)
	if err != nil {
		t.Fatal(err)
	}
	if spliceFallbackCount.Load() != before {
		t.Fatalf("fell back to re-encoding:\n%s", out)
	}
	requireSameComments(t, base, string(out))
}

func TestPatchedSaveMatchesRepeatedCommentTextToTheMovedEntry(t *testing.T) {
	const flat = "gemini-api-key:\n  - api-key: g1\n    models:\n      - name: m1\n        alias: a1\n    # note\n  - api-key: g2\n    models:\n      - name: m2\n        alias: a2\n    # note\n  - api-key: g3\n"
	for _, newline := range []string{"\n", "\r\n"} {
		base := strings.ReplaceAll(flat, "\n", newline)
		file := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(file, []byte(base), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := LoadConfig(file)
		if err != nil {
			t.Fatal(err)
		}
		cfg.GeminiKey = []GeminiKey{cfg.GeminiKey[0], cfg.GeminiKey[2], cfg.GeminiKey[1]}
		if err = SaveConfigPreserveComments(file, cfg); err != nil {
			t.Fatal(err)
		}
		data, _ := os.ReadFile(file)
		requireSameComments(t, base, string(data))
	}
}
