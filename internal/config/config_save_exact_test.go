package config

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"
)

// Each case states the whole file, so anything a save adds, drops, moves or restyles fails it.
func TestSaveChangesOnlyTheEditedLines(t *testing.T) {
	home, errHome := os.UserHomeDir()
	if errHome != nil {
		t.Fatal(errHome)
	}
	for _, tc := range []struct {
		name, raw, want string
		change          func(*Config)
	}{
		{
			name:   "plugin with an empty config",
			raw:    "plugins:\n  enabled: true\n\n# rest\nx-own: 1\n",
			want:   "plugins:\n  enabled: true\n  configs:\n    demo: {}\n\n# rest\nx-own: 1\n",
			change: func(cfg *Config) { cfg.Plugins.Configs = map[string]PluginInstanceConfig{"demo": {}} },
		},
		{
			name:   "last plugin removed",
			raw:    "debug: false\nplugins:\n  enabled: true\n  configs:\n    demo:\n      enabled: true\n",
			want:   "debug: false\nplugins:\n  enabled: true\n",
			change: func(cfg *Config) { cfg.Plugins.Configs = nil },
		},
		{
			name:   "resolved auth dir is not added",
			raw:    "port: 8317\n",
			want:   "port: 8317\ndebug: true\n",
			change: func(cfg *Config) { cfg.AuthDir, cfg.Debug = filepath.Join(home, ".cli-proxy-api"), true },
		},
		{
			name:   "resolved auth dir keeps the file's text",
			raw:    "auth-dir: ~/.cli-proxy-api # mine\ndebug: false\n",
			want:   "auth-dir: ~/.cli-proxy-api # mine\ndebug: true\n",
			change: func(cfg *Config) { cfg.AuthDir, cfg.Debug = filepath.Join(home, ".cli-proxy-api"), true },
		},
		{
			name:   "another auth dir is written",
			raw:    "auth-dir: ~/.cli-proxy-api # mine\n",
			want:   "auth-dir: /srv/auth # mine\n",
			change: func(cfg *Config) { cfg.AuthDir = "/srv/auth" },
		},
		{
			name:   "plugins dir as the user wrote it",
			raw:    "plugins:\n  dir: ./plugins # here\n",
			want:   "plugins:\n  dir: ~/plugins/ # here\n",
			change: func(cfg *Config) { cfg.Plugins.Dir = "~/plugins/" },
		},
		{
			name:   "client key list in a v8 file survives a new credential",
			raw:    "config-version: 8\napi-keys: [client] # mine\n",
			want:   "config-version: 8\napi-keys: [client] # mine\ngemini-api-key:\n  - api-key: g\n",
			change: func(cfg *Config) { cfg.GeminiKey = []GeminiKey{{APIKey: "g"}} },
		},
		{
			name:   "new credential without unset fields",
			raw:    "debug: false\n",
			want:   "debug: false\ngemini-api-key:\n  - api-key: k\n",
			change: func(cfg *Config) { cfg.GeminiKey = []GeminiKey{{APIKey: "k"}} },
		},
		{
			name:   "header key the loader trims",
			raw:    "gemini-api-key:\n  - api-key: k\n    headers:\n      ' X-A ': '1' # one\n",
			want:   "gemini-api-key:\n  - api-key: k\n    headers:\n      ' X-A ': '2' # one\n",
			change: func(cfg *Config) { cfg.GeminiKey[0].Headers = map[string]string{"X-A": "2"} },
		},
		{
			name:   "list value the loader lowercases",
			raw:    "gemini-api-key:\n  - api-key: k\n    excluded-models:\n      - GPT-4 # big\n",
			want:   "gemini-api-key:\n  - api-key: k\n    excluded-models:\n      - GPT-4 # big\n      - other\n",
			change: func(cfg *Config) { cfg.GeminiKey[0].ExcludedModels = []string{"gpt-4", "other"} },
		},
		{
			name:   "emptied legacy map",
			raw:    "oauth-excluded-models:\n  codex: [a]\ndebug: false\n",
			want:   "debug: false\n",
			change: func(cfg *Config) { cfg.OAuthExcludedModels = nil },
		},
		{
			name:   "emptied block",
			raw:    "config-version: 8\noauth:\n  providers:\n    antigravity:\n      refresh-lead: 10m\n",
			want:   "config-version: 8\n",
			change: func(cfg *Config) { cfg.Antigravity.RefreshLead = "" },
		},
		{
			name:   "last credential removed with its comment",
			raw:    "gemini-api-key: # list\n  # one\n  - api-key: k\n\n\n# rest\ndebug: false\n",
			want:   "gemini-api-key: [] # list\n\n\n# rest\ndebug: false\n",
			change: func(cfg *Config) { cfg.GeminiKey = nil },
		},
		{
			name:   "one key of a shared group gets a list",
			raw:    "config-version: 8\napi-keys:\n  claude:\n    - name: g\n      base-url: https://x.test\n      keys:\n        - api-key: a # first\n        - api-key: b\n\n\n# rest\ndebug: false\n",
			want:   "config-version: 8\napi-keys:\n  claude:\n    - name: g\n      base-url: https://x.test\n      keys:\n        - api-key: a # first\n          models:\n            - name: m\n              alias: z\n        - api-key: b\n\n\n# rest\ndebug: false\n",
			change: func(cfg *Config) { cfg.ClaudeKey[0].Models = []ClaudeModel{{Name: "m", Alias: "z"}} },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := ParseConfigBytes([]byte(tc.raw))
			if err != nil {
				t.Fatal(err)
			}
			tc.change(cfg)
			got, _, err := renderConfigSavePatched([]byte(tc.raw), cfg)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.want {
				t.Fatalf("got:\n%s\nwant:\n%s", got, tc.want)
			}
		})
	}
}

// A rewritten line keeps its trailing comment exactly once. The value node handed to the
// splicer carries the source comment, as the v8 PUT and PATCH handlers copy it there.
func TestSaveKeepsARewrittenLinesCommentOnce(t *testing.T) {
	saveWithTokenValue := func(t *testing.T, raw string, token yaml.Node) string {
		t.Helper()
		cfg, err := ParseConfigBytes([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		plugin := cfg.Plugins.Configs["demo"]
		for i := 0; i+1 < len(plugin.Raw.Content); i += 2 {
			if plugin.Raw.Content[i].Value == "token" {
				value := plugin.Raw.Content[i+1]
				token.LineComment = value.LineComment
				*value = token
			}
		}
		got, _, err := renderConfigSavePatched([]byte(raw), cfg)
		if err != nil {
			t.Fatal(err)
		}
		return string(got)
	}
	t.Run("plugin value becomes multi-line and back", func(t *testing.T) {
		raw := "plugins:\n  configs:\n    demo:\n      token: abc # t\n"
		multiLine := saveWithTokenValue(t, raw, yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "line1\nline2", Style: yaml.LiteralStyle})
		wantMultiLine := "plugins:\n  configs:\n    demo:\n      token: |- # t\n        line1\n        line2\n"
		if multiLine != wantMultiLine {
			t.Fatalf("multi-line got:\n%s\nwant:\n%s", multiLine, wantMultiLine)
		}
		back := saveWithTokenValue(t, multiLine, yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "abc"})
		if back != raw {
			t.Fatalf("back got:\n%s\nwant:\n%s", back, raw)
		}
	})
	t.Run("plugin flow value becomes a scalar", func(t *testing.T) {
		got := saveWithTokenValue(t, "plugins:\n  configs:\n    demo:\n      token: [a, b] # t\n", yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "x"})
		want := "plugins:\n  configs:\n    demo:\n      token: x # t\n"
		if got != want {
			t.Fatalf("got:\n%s\nwant:\n%s", got, want)
		}
	})
}

// An empty collection carries no flow style: entries added to it are written in block style,
// while a non-empty flow list keeps its own style.
func TestSaveAddsEntriesToEmptyCollectionInBlockStyle(t *testing.T) {
	for _, tc := range []struct {
		name, raw, want string
		change          func(*Config)
	}{
		{
			name:   "claude key list empty with a comment",
			raw:    "claude-api-key: [] # c\n",
			want:   "claude-api-key: # c\n  - api-key: a\n  - api-key: b\n",
			change: func(cfg *Config) { cfg.ClaudeKey = []ClaudeKey{{APIKey: "a"}, {APIKey: "b"}} },
		},
		{
			name:   "v8 gemini list empty",
			raw:    "config-version: 8\napi-keys:\n  gemini: []\n",
			want:   "config-version: 8\napi-keys:\n  gemini:\n    - name: gemini-1\n      keys:\n        - api-key: a\n        - api-key: b\n",
			change: func(cfg *Config) { cfg.GeminiKey = []GeminiKey{{APIKey: "a"}, {APIKey: "b"}} },
		},
		{
			name:   "flow client key list keeps its style",
			raw:    "api-keys: [a, b]\n",
			want:   "api-keys: [a, b, c]\n",
			change: func(cfg *Config) { cfg.APIKeys = []string{"a", "b", "c"} },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := ParseConfigBytes([]byte(tc.raw))
			if err != nil {
				t.Fatal(err)
			}
			tc.change(cfg)
			got, _, err := renderConfigSavePatched([]byte(tc.raw), cfg)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.want {
				t.Fatalf("got:\n%s\nwant:\n%s", got, tc.want)
			}
		})
	}
}

// A group without keys keeps its place: after the nearest earlier group that survives,
// or at the front when none does.
func TestSaveKeepsEmptyGroupsAtTheirPlace(t *testing.T) {
	raw := "config-version: 8\napi-keys:\n  claude:\n" +
		"    - name: e0\n      base-url: https://e0.test\n      keys: []\n" +
		"    - name: g1\n      base-url: https://g1.test\n      keys:\n        - api-key: k1\n" +
		"    - name: e2\n      base-url: https://e2.test\n      keys: []\n" +
		"    - name: g3\n      base-url: https://g3.test\n      keys:\n        - api-key: k3\n" +
		"    - name: e4\n      base-url: https://e4.test\n      keys: []\n"
	want := "config-version: 8\napi-keys:\n  claude:\n" +
		"    - name: e0\n      base-url: https://e0.test\n      keys: []\n" +
		"    - name: g1\n      base-url: https://g3.test\n      keys:\n        - api-key: k3b\n" +
		"    - name: e2\n      base-url: https://e2.test\n      keys: []\n" +
		"    - name: g3\n      base-url: https://g3.test\n      keys:\n        - api-key: k5\n" +
		"    - name: e4\n      base-url: https://e4.test\n      keys: []\n"
	cfg, err := ParseConfigBytes([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	cfg.ClaudeKey = []ClaudeKey{
		{APIKey: "k3b", BaseURL: "https://g3.test"},
		{APIKey: "k5", BaseURL: "https://g3.test"},
	}
	got, _, err := renderConfigSavePatched([]byte(raw), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

// A file without a final line break is edited like any other: the last line gets its break first.
func TestSaveEditsFileWithoutFinalLineBreak(t *testing.T) {
	for _, tc := range []struct {
		name, raw, want string
		change          func(*Config)
	}{
		{
			name:   "prefix and new key",
			raw:    "port: 1\ngemini-api-key:\n  - api-key: a",
			want:   "port: 1\ngemini-api-key:\n  - api-key: a\n    prefix: team\ndebug: true",
			change: func(cfg *Config) { cfg.GeminiKey[0].Prefix, cfg.Debug = "team", true },
		},
		{
			name:   "prefix and new key with CRLF",
			raw:    "port: 1\r\ngemini-api-key:\r\n  - api-key: a",
			want:   "port: 1\r\ngemini-api-key:\r\n  - api-key: a\r\n    prefix: team\r\ndebug: true",
			change: func(cfg *Config) { cfg.GeminiKey[0].Prefix, cfg.Debug = "team", true },
		},
		{
			name:   "prefix and new key with BOM",
			raw:    "\uFEFFport: 1\ngemini-api-key:\n  - api-key: a",
			want:   "\uFEFFport: 1\ngemini-api-key:\n  - api-key: a\n    prefix: team\ndebug: true",
			change: func(cfg *Config) { cfg.GeminiKey[0].Prefix, cfg.Debug = "team", true },
		},
		{
			name:   "last list entry deleted",
			raw:    "gemini-api-key:\n  - api-key: a\n  - api-key: b",
			want:   "gemini-api-key:\n  - api-key: a",
			change: func(cfg *Config) { cfg.GeminiKey = cfg.GeminiKey[:1] },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := ParseConfigBytes([]byte(tc.raw))
			if err != nil {
				t.Fatal(err)
			}
			tc.change(cfg)
			got, _, err := renderConfigSavePatched([]byte(tc.raw), cfg)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.want {
				t.Fatalf("got:\n%q\nwant:\n%q", got, tc.want)
			}
		})
	}
}

func TestSaveRefusesWhatWouldNotLoadBack(t *testing.T) {
	for _, tc := range []struct {
		name, raw, want string
		change          func(*Config)
	}{
		{"partly zero in-flight limits", "debug: false\n", "in-flight", func(cfg *Config) { cfg.CredentialInFlight.MaxPartCount = 0 }},
		{"in-flight limit set to zero", "credential-in-flight:\n  max-aggregate-groups: 500\n", "in-flight", func(cfg *Config) { cfg.CredentialInFlight.MaxAggregateGroups = 0 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(file, []byte(tc.raw), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := ParseConfigBytes([]byte(tc.raw))
			if err != nil {
				t.Fatal(err)
			}
			tc.change(cfg)
			if err = SaveConfigPreserveComments(file, cfg); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want one naming %q", err, tc.want)
			}
			if data, _ := os.ReadFile(file); string(data) != tc.raw {
				t.Fatalf("a refused save changed the file:\n%s", data)
			}
		})
	}
	if _, _, err := renderConfigSavePatched([]byte("debug: false\n"), nil); err == nil {
		t.Fatal("a nil config was saved")
	}
}

// An entry whose child edit cannot be spliced is replaced as a whole. Edits the child
// queued before it failed must not survive, or they overlap the replacement and the
// whole file is re-encoded, losing the blank lines around the entry.
func TestSaveKeepsLinesAroundAnEntryReplacedAfterAChildEdit(t *testing.T) {
	const tail = "\n\n\n# rest\ndebug: false\n"
	for _, tc := range []struct {
		name, raw, want string
		change          func(*Config)
	}{
		{
			name:   "claude key rewritten with a prefix",
			raw:    "claude-api-key:\n  - api-key: old" + tail,
			want:   "claude-api-key:\n  - api-key: new\n    prefix: team" + tail,
			change: func(cfg *Config) { cfg.ClaudeKey[0] = ClaudeKey{APIKey: "new", Prefix: "team"} },
		},
		{
			name:   "model entry rewritten with an alias",
			raw:    "claude-api-key:\n  - api-key: k\n    models:\n      - name: a" + tail,
			want:   "claude-api-key:\n  - api-key: k\n    models:\n      - name: b\n        alias: z" + tail,
			change: func(cfg *Config) { cfg.ClaudeKey[0].Models[0] = ClaudeModel{Name: "b", Alias: "z"} },
		},
		{
			name: "openai key entry rewritten with a proxy",
			raw:  "openai-compatibility:\n  - name: alpha\n    base-url: https://alpha.example\n    api-key-entries:\n      - api-key: a1" + tail,
			want: "openai-compatibility:\n  - name: alpha\n    base-url: https://alpha.example\n    api-key-entries:\n      - api-key: a2\n        proxy-url: http://p" + tail,
			change: func(cfg *Config) {
				cfg.OpenAICompatibility[0].APIKeyEntries[0] = OpenAICompatibilityAPIKey{APIKey: "a2", ProxyURL: "http://p"}
			},
		},
		{
			name: "grouped key rewritten with a prefix",
			raw:  "config-version: 8\napi-keys:\n  claude:\n    - name: g\n      base-url: https://x.test\n      keys:\n        - api-key: a\n          x-note: n\n        - api-key: b" + tail,
			want: "config-version: 8\napi-keys:\n  claude:\n    - name: g\n      base-url: https://x.test\n      keys:\n        - api-key: a\n          x-note: n\n        - api-key: c\n          prefix: team" + tail,
			change: func(cfg *Config) {
				cfg.ClaudeKey[1] = ClaudeKey{APIKey: "c", BaseURL: "https://x.test", Prefix: "team"}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := ParseConfigBytes([]byte(tc.raw))
			if err != nil {
				t.Fatal(err)
			}
			tc.change(cfg)
			got, _, err := renderConfigSavePatched([]byte(tc.raw), cfg)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.want {
				t.Fatalf("got:\n%s\nwant:\n%s", got, tc.want)
			}
		})
	}
}

// A save edits the spelling of a key the loader keeps. A key the loader drops is
// reused for a new value, so no second key appears beside it.
func TestSaveEditsTheSpellingTheLoaderKeeps(t *testing.T) {
	flatHeaders := "claude-api-key:\n  - api-key: sk\n    headers:\n      ' X-A': '1'\n      X-A: ''\n      B: '3'\n"
	groupHeaders := "config-version: 8\napi-keys:\n  claude:\n    - name: g\n      keys:\n        - api-key: sk\n          headers:\n            ' X-A': '1'\n            X-A: ''\n            B: '3'\n"
	cloakWords := "claude-api-key:\n  - api-key: sk\n    cloak:\n      sensitive-words-replace:\n        'foo ': ''\n        bar: b\n"
	for _, tc := range []struct {
		name, raw, want string
		change          func(*Config)
	}{
		{
			name:   "flat header changed under a spaced name",
			raw:    flatHeaders,
			want:   "claude-api-key:\n  - api-key: sk\n    headers:\n      ' X-A': '2'\n      X-A: ''\n      B: '3'\n",
			change: func(cfg *Config) { cfg.ClaudeKey[0].Headers = map[string]string{"X-A": "2", "B": "3"} },
		},
		{
			name:   "flat header deleted under a spaced name",
			raw:    flatHeaders,
			want:   "claude-api-key:\n  - api-key: sk\n    headers:\n      X-A: ''\n      B: '3'\n",
			change: func(cfg *Config) { cfg.ClaudeKey[0].Headers = map[string]string{"B": "3"} },
		},
		{
			name:   "grouped header changed under a spaced name",
			raw:    groupHeaders,
			want:   "config-version: 8\napi-keys:\n  claude:\n    - name: g\n      keys:\n        - api-key: sk\n          headers:\n            ' X-A': '2'\n            X-A: ''\n            B: '3'\n",
			change: func(cfg *Config) { cfg.ClaudeKey[0].Headers = map[string]string{"X-A": "2", "B": "3"} },
		},
		{
			name:   "grouped header deleted under a spaced name",
			raw:    groupHeaders,
			want:   "config-version: 8\napi-keys:\n  claude:\n    - name: g\n      keys:\n        - api-key: sk\n          headers:\n            X-A: ''\n            B: '3'\n",
			change: func(cfg *Config) { cfg.ClaudeKey[0].Headers = map[string]string{"B": "3"} },
		},
		{
			name:   "header changed beside a null spaced name",
			raw:    "claude-api-key:\n  - api-key: sk\n    headers:\n      X-A: '1'\n      ' X-A': null\n",
			want:   "claude-api-key:\n  - api-key: sk\n    headers:\n      X-A: '2'\n      ' X-A': null\n",
			change: func(cfg *Config) { cfg.ClaudeKey[0].Headers = map[string]string{"X-A": "2"} },
		},
		{
			name:   "header changed beside a tilde spaced name",
			raw:    "claude-api-key:\n  - api-key: sk\n    headers:\n      X-A: '1'\n      ' X-A': ~\n",
			want:   "claude-api-key:\n  - api-key: sk\n    headers:\n      X-A: '2'\n      ' X-A': ~\n",
			change: func(cfg *Config) { cfg.ClaudeKey[0].Headers = map[string]string{"X-A": "2"} },
		},
		{
			name:   "commented empty header takes the new value",
			raw:    "claude-api-key:\n  - api-key: sk\n    headers:\n      ' X-A': '' # c\n",
			want:   "claude-api-key:\n  - api-key: sk\n    headers:\n      ' X-A': '2' # c\n",
			change: func(cfg *Config) { cfg.ClaudeKey[0].Headers = map[string]string{"X-A": "2"} },
		},
		{
			name:   "cloak word deleted under a spaced name",
			raw:    cloakWords,
			want:   "claude-api-key:\n  - api-key: sk\n    cloak:\n      sensitive-words-replace:\n        bar: b\n",
			change: func(cfg *Config) { cfg.ClaudeKey[0].Cloak.SensitiveWordsReplace = map[string]string{"bar": "b"} },
		},
		{
			name: "cloak word changed under a spaced name",
			raw:  cloakWords,
			want: "claude-api-key:\n  - api-key: sk\n    cloak:\n      sensitive-words-replace:\n        'foo ': 'x'\n        bar: b\n",
			change: func(cfg *Config) {
				cfg.ClaudeKey[0].Cloak.SensitiveWordsReplace = map[string]string{"foo": "x", "bar": "b"}
			},
		},
		{
			name:   "oauth channel changed beside an empty and a null spelling",
			raw:    "oauth-excluded-models:\n  Codex: [a]\n  codex: []\n  CODEX: null\n",
			want:   "oauth-excluded-models:\n  Codex: [b]\n  codex: []\n  CODEX: null\n",
			change: func(cfg *Config) { cfg.OAuthExcludedModels = map[string][]string{"codex": {"b"}} },
		},
		{
			name:   "oauth channel changed beside an empty and a list spelling",
			raw:    "oauth-excluded-models:\n  Codex: [a]\n  codex: []\n  CODEX: ['']\n",
			want:   "oauth-excluded-models:\n  Codex: [b]\n  codex: []\n  CODEX: ['']\n",
			change: func(cfg *Config) { cfg.OAuthExcludedModels = map[string][]string{"codex": {"b"}} },
		},
		{
			name:   "oauth channel set from an empty commented spelling",
			raw:    "oauth-excluded-models:\n  Codex: [] # c\n",
			want:   "oauth-excluded-models:\n  Codex: # c\n    - a\n",
			change: func(cfg *Config) { cfg.OAuthExcludedModels = map[string][]string{"codex": {"a"}} },
		},
		{
			name: "changing a pattern pair's replacement keeps its comments",
			raw: `antigravity:
  # keep section comment
  sensitive-patterns-replace:
    # keep rule comment
    - pattern: '(?m)^RFC 2119[^\n]*\n?' # keep pattern comment
      replacement: "" # keep replacement comment
`,
			want: `antigravity:
  # keep section comment
  sensitive-patterns-replace:
    # keep rule comment
    - pattern: '(?m)^RFC 2119[^\n]*\n?' # keep pattern comment
      replacement: "X" # keep replacement comment
`,
			change: func(cfg *Config) { cfg.Antigravity.SensitivePatternsReplace[0].Replacement = "X" },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := []byte(tc.raw)
			cfg, err := ParseConfigBytes(raw)
			if err != nil {
				t.Fatal(err)
			}
			tc.change(cfg)
			got, _, err := renderConfigSavePatched(raw, cfg)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.want {
				t.Fatalf("got:\n%s\nwant:\n%s", got, tc.want)
			}
		})
	}
}

// Clearing the antigravity word map must remove a spaced key the loader keeps.
func TestSaveClearsAntigravityWordMapWithSpacedKey(t *testing.T) {
	raw := []byte("debug: false\nantigravity:\n  sensitive-words-replace:\n    'foo ': ''\n    bar: b\n")
	cfg, err := ParseConfigBytes(raw)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Antigravity.SensitiveWordsReplace = nil
	got, _, err := renderConfigSavePatched(raw, cfg)
	if err != nil {
		t.Fatalf("clearing the map was refused: %v", err)
	}
	reloaded, err := ParseConfigBytes(got)
	if err != nil || len(reloaded.Antigravity.SensitiveWordsReplace) != 0 {
		t.Fatalf("map not cleared: %v\n%s", err, got)
	}
	if strings.Contains(string(got), "foo") || strings.Contains(string(got), "bar") {
		t.Fatalf("cleared entries still written:\n%s", got)
	}
}

// wordMap is a map of strings saved as a block of entries under header.
type wordMap struct {
	header    string // YAML that opens the map
	indent    string // indentation of the map's entries
	dropEmpty bool   // the loader drops an entry whose value is empty
	get       func(*Config) map[string]string
	set       func(*Config, map[string]string)
}

// TestSaveRandomWordMapEditsStayExact runs seeded random edits over maps whose names are
// spelled apart, with at most one spelling kept per name. Every save must succeed, reload
// as wanted, keep every untouched entry line verbatim and add no key.
func TestSaveRandomWordMapEditsStayExact(t *testing.T) {
	maps := []struct {
		label string
		m     wordMap
	}{
		{"headers", wordMap{
			header: "claude-api-key:\n  - api-key: sk\n    headers:\n", indent: "      ", dropEmpty: true,
			get: func(cfg *Config) map[string]string { return cfg.ClaudeKey[0].Headers },
			set: func(cfg *Config, words map[string]string) { cfg.ClaudeKey[0].Headers = words },
		}},
		{"antigravity sensitive words", wordMap{
			header: "antigravity:\n  sensitive-words-replace:\n", indent: "    ",
			get: func(cfg *Config) map[string]string { return cfg.Antigravity.SensitiveWordsReplace },
			set: func(cfg *Config, words map[string]string) { cfg.Antigravity.SensitiveWordsReplace = words },
		}},
	}
	names := []string{"X-A", "X-B", "Foo"}
	for _, entry := range maps {
		t.Run(entry.label, func(t *testing.T) {
			m := entry.m
			rng := rand.New(rand.NewPCG(1, 2))
			for iter := range 300 {
				type line struct{ name, text string }
				var lines []line
				known := map[string]string{}
				for _, name := range names {
					if rng.IntN(3) == 0 {
						continue
					}
					spellings := []string{name, " " + name, name + " "}
					kept := rng.IntN(len(spellings))
					value := []string{"1", "2"}[rng.IntN(2)]
					known[name] = value
					lines = append(lines, line{name, fmt.Sprintf("%s'%s': '%s'", m.indent, spellings[kept], value)})
					for i, spelling := range spellings {
						if m.dropEmpty && i != kept && rng.IntN(2) == 0 {
							lines = append(lines, line{name, fmt.Sprintf("%s'%s': ''", m.indent, spelling)})
						}
					}
				}
				rng.Shuffle(len(lines), func(i, j int) { lines[i], lines[j] = lines[j], lines[i] })
				var raw strings.Builder
				raw.WriteString(m.header)
				for _, l := range lines {
					raw.WriteString(l.text + "\n")
				}

				wanted := map[string]string{}
				for name, value := range known {
					wanted[name] = value
				}
				for _, name := range names {
					switch rng.IntN(3) {
					case 0:
						delete(wanted, name)
					case 1:
						wanted[name] = []string{"1", "2"}[rng.IntN(2)]
					}
				}

				cfg, err := ParseConfigBytes([]byte(raw.String()))
				if err != nil {
					t.Fatalf("iteration %d: fixture does not load: %v\n%s", iter, err, raw.String())
				}
				m.set(cfg, wanted)
				got, _, err := renderConfigSavePatched([]byte(raw.String()), cfg)
				if err != nil {
					t.Fatalf("iteration %d: save refused: %v\n%s", iter, err, raw.String())
				}
				reloaded, err := ParseConfigBytes(got)
				if err != nil {
					t.Fatalf("iteration %d: saved config does not load: %v\n%s", iter, err, got)
				}
				if words := m.get(reloaded); len(words) != 0 || len(wanted) != 0 {
					if !reflect.DeepEqual(words, wanted) {
						t.Fatalf("iteration %d: reloaded %v, want %v\n%s", iter, words, wanted, got)
					}
				}
				// Clearing every header also removes the block the loader dropped entries from.
				if m.dropEmpty && len(wanted) == 0 {
					continue
				}
				for _, l := range lines {
					knownValue, wasKnown := known[l.name]
					wantValue, isWanted := wanted[l.name]
					if wasKnown == isWanted && knownValue == wantValue && !strings.Contains(string(got), l.text+"\n") {
						t.Fatalf("iteration %d: untouched line %q missing:\n%s", iter, l.text, got)
					}
				}
				for _, out := range strings.Split(string(got), "\n") {
					rest := strings.TrimPrefix(out, m.indent)
					if rest == out || rest == "" || strings.HasPrefix(rest, " ") {
						continue
					}
					key := strings.TrimSpace(strings.Trim(strings.SplitN(rest, ":", 2)[0], "'"))
					if !slices.Contains(names, key) {
						t.Fatalf("iteration %d: unexpected key %q:\n%s", iter, key, got)
					}
				}
			}
		})
	}
}

// The loader trims header names but does not merge them by letter case, so a file key
// that matches a saved name exactly keeps that name; the case-folded name stays its own.
func TestSaveKeepsAnExactHeaderNameOverACaseFoldedOne(t *testing.T) {
	const raw = "gemini-api-key:\n  - api-key: k\n    headers:\n      ' X-A ': '1'\n"
	cfg, err := ParseConfigBytes([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	cfg.GeminiKey[0].Headers = map[string]string{"X-A": "1", "x-a": "2"}
	got, _, err := renderConfigSavePatched([]byte(raw), cfg)
	if err != nil {
		t.Fatal(err)
	}
	reloaded, err := ParseConfigBytes(got)
	if err != nil {
		t.Fatalf("saved config does not load: %v\n%s", err, got)
	}
	if want := map[string]string{"X-A": "1", "x-a": "2"}; !reflect.DeepEqual(reloaded.GeminiKey[0].Headers, want) {
		t.Fatalf("headers = %v, want %v\n%s", reloaded.GeminiKey[0].Headers, want, got)
	}
}

// NaN loads as a float that is not equal to itself, so comparing the file with what it
// loads as must still treat two NaN values as equal, or any rewrite of the file is refused.
func TestNaNSurvivesStartupAndSave(t *testing.T) {
	const raw = "port: 1\nserver:\n  port: 2\n  server-id: c240a824-c4b1-45bb-9633-9cecbdcd02b0\nplugins:\n  configs:\n    p:\n      x: .nan\n"
	file := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(file, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(file)
	if err != nil {
		t.Fatalf("startup refused a file holding .nan: %v", err)
	}
	cfg.Debug = true
	if err = SaveConfigPreserveComments(file, cfg); err != nil {
		t.Fatalf("save refused a file holding .nan: %v", err)
	}
	saved, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(saved), "x: .nan") || !strings.Contains(string(saved), "debug: true") {
		t.Fatalf("saved file lost the NaN or the edit:\n%s", saved)
	}
}

// Header names that differ only by surrounding spaces load to one name. The same file
// must load the same value every time and its saves must not be refused at random.
func TestHeaderNamesDifferingOnlyBySpacesLoadDeterministically(t *testing.T) {
	const raw = "gemini-api-key:\n  - api-key: k\n    headers:\n      'X-A': '1'\n      ' X-A': '2'\ndebug: false\n"
	for range 50 {
		cfg, err := ParseConfigBytes([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		if got := cfg.GeminiKey[0].Headers["X-A"]; got != "1" {
			t.Fatalf("X-A loaded as %q, want the exact name's value \"1\"", got)
		}
		cfg.Debug = true
		if _, _, err = renderConfigSavePatched([]byte(raw), cfg); err != nil {
			t.Fatalf("a save of an unrelated setting was refused: %v", err)
		}
	}
}

// A rewritten list item whose child line carries the comment keeps that comment once, and the blank lines after it survive.
func TestSaveRewrittenItemKeepsCommentOnceAndBlankLines(t *testing.T) {
	const tail = "\n\n# rest\nport: 1\n"
	for _, tc := range []struct {
		name, raw, want string
		change          func(*Config)
	}{
		{
			name:   "gemini key and proxy url",
			raw:    "gemini-api-key:\n  - api-key: o2 # o2\n" + tail,
			want:   "gemini-api-key:\n  - api-key: k2 # o2\n    proxy-url: p\n" + tail,
			change: func(cfg *Config) { cfg.GeminiKey[0].APIKey, cfg.GeminiKey[0].ProxyURL = "k2", "p" },
		},
		{
			name:   "claude model name and alias",
			raw:    "claude-api-key:\n  - api-key: k\n    models:\n      - name: a # m\n" + tail,
			want:   "claude-api-key:\n  - api-key: k\n    models:\n      - name: b # m\n        alias: z\n" + tail,
			change: func(cfg *Config) { cfg.ClaudeKey[0].Models[0].Name, cfg.ClaudeKey[0].Models[0].Alias = "b", "z" },
		},
		{
			name: "openai entry key and proxy url",
			raw:  "openai-compatibility:\n  - name: o\n    base-url: https://o\n    api-key-entries:\n      - api-key: o2 # o2\n" + tail,
			want: "openai-compatibility:\n  - name: o\n    base-url: https://o\n    api-key-entries:\n      - api-key: k2 # o2\n        proxy-url: p\n" + tail,
			change: func(cfg *Config) {
				cfg.OpenAICompatibility[0].APIKeyEntries[0].APIKey, cfg.OpenAICompatibility[0].APIKeyEntries[0].ProxyURL = "k2", "p"
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := ParseConfigBytes([]byte(tc.raw))
			if err != nil {
				t.Fatal(err)
			}
			tc.change(cfg)
			got, _, err := renderConfigSavePatched([]byte(tc.raw), cfg)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.want {
				t.Fatalf("got:\n%q\nwant:\n%q", got, tc.want)
			}
		})
	}
}

// A file without a final break keeps its comment and blank lines through no-op, edit, add, delete, startup and CRLF saves.
func TestSaveKeepsCommentAndBlankLinesWithoutFinalBreak(t *testing.T) {
	const raw = "# c\nport: 1\n\n\ndebug: false"
	for _, tc := range []struct {
		name, raw, want string
		change          func(*Config)
	}{
		{name: "no-op", raw: raw, want: raw, change: func(*Config) {}},
		{name: "one value", raw: raw, want: "# c\nport: 1\n\n\ndebug: true", change: func(cfg *Config) { cfg.Debug = true }},
		{name: "added key", raw: raw, want: "# c\nport: 1\n\n\ndebug: false\nlogging-to-file: true", change: func(cfg *Config) { cfg.LoggingToFile = true }},
		{
			name:   "deleted last entry",
			raw:    "# c\nport: 1\n\n\ngemini-api-key:\n  - api-key: a\n  - api-key: b",
			want:   "# c\nport: 1\n\n\ngemini-api-key:\n  - api-key: a",
			change: func(cfg *Config) { cfg.GeminiKey = cfg.GeminiKey[:1] },
		},
		{name: "CRLF one value", raw: "# c\r\nport: 1\r\n\r\n\r\ndebug: false", want: "# c\r\nport: 1\r\n\r\n\r\ndebug: true", change: func(cfg *Config) { cfg.Debug = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := ParseConfigBytes([]byte(tc.raw))
			if err != nil {
				t.Fatal(err)
			}
			tc.change(cfg)
			got, _, err := renderConfigSavePatched([]byte(tc.raw), cfg)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.want {
				t.Fatalf("got:\n%q\nwant:\n%q", got, tc.want)
			}
		})
	}
	t.Run("startup adds server id", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadConfig(path); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(string(data), raw+"\n") || !strings.Contains(string(data), "server-id:") {
			t.Fatalf("startup altered the comment or blank lines:\n%q", data)
		}
	})
}

// The loader drops empty headers and never merges header names by letter case, so a dropped file key is no competing spelling.
func TestSaveHeaderEditIgnoresKeysTheLoaderDrops(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		headers   map[string]string
	}{
		{name: "empty lowercase key", raw: "gemini-api-key:\n  - api-key: k\n    headers:\n      x-a: ''\n", headers: map[string]string{"X-A": "1"}},
		{name: "letter case differs, empty value dropped", raw: "gemini-api-key:\n  - api-key: k\n    headers:\n      X-A: '1'\n      x-a: ''\n", headers: map[string]string{"X-A": "2"}},
		{name: "padded name dropped", raw: "gemini-api-key:\n  - api-key: k\n    headers:\n      X-A: '1'\n      ' X-A': ''\n", headers: map[string]string{"X-A": "2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := ParseConfigBytes([]byte(tc.raw))
			if err != nil {
				t.Fatal(err)
			}
			cfg.GeminiKey[0].Headers = tc.headers
			got, _, err := renderConfigSavePatched([]byte(tc.raw), cfg)
			if err != nil {
				t.Fatalf("valid header edit refused: %v", err)
			}
			reloaded, err := ParseConfigBytes(got)
			if err != nil {
				t.Fatal(err)
			}
			if fmt.Sprint(reloaded.GeminiKey[0].Headers) != fmt.Sprint(tc.headers) {
				t.Fatalf("saved headers %v, want %v:\n%s", reloaded.GeminiKey[0].Headers, tc.headers, got)
			}
		})
	}
}
