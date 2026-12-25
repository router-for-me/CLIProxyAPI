package config

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"
)

// settingSamples holds two valid values, as YAML, for the settings that reject or
// discard a generated one. Keys are flat setting paths.
var settingSamples = map[string][2]string{
	"trusted-proxies":                               {"[10.0.0.1]", "[10.0.0.2, 192.168.0.0/16]"},
	"models.catalog":                                {"https://a.example/m.json", "https://b.example/m.json"},
	"models.codex-catalog":                          {"https://a.example/c.json", "https://b.example/c.json"},
	"models.devin-catalog":                          {"https://a.example/d.json", "https://b.example/d.json"},
	"kv-store.thought-signature-ttl":                {"1h", "2h"},
	"kv-store.sync-mode":                            {"sync", "batch"},
	"kv-store.ttl-refresh-threshold":                {"0.25", "0.5"},
	"remote-management.secret-key":                  {"$2a$04$zzzzzzzzzzzzzzzzzzzzzuA0KfvvPuhwhCO0LTyJv0S2W2wWgSe7S", "$2a$04$yyyyyyyyyyyyyyyyyyyyyuA0KfvvPuhwhCO0LTyJv0S2W2wWgSe7S"},
	"kv-store.sync-interval":                        {"1s", "2s"},
	"client.codex.web-search-result-cache.ttl":      {"1h", "2h"},
	"antigravity.aicode-endpoint-mode":              {"auto", "v1alpha"},
	"antigravity.refresh-mode":                      {"lazy", "proactive"},
	"antigravity.refresh-lead":                      {"10m", "20m"},
	"antigravity.tos-pause-window":                  {"1h", "off"},
	"antigravity.user-agent-platform":               {"host", "linux/amd64"},
	"antigravity.connection-pool.idle-conn-timeout": {"30s", "1m"},
	"meta.connection-pool.idle-conn-timeout":        {"30s", "1m"},
	"claude-header-defaults.client-request-id":      {`"off"`, "passthrough"},
	"credential-in-flight.snapshot-interval":        {"1s", "3s"},
	"credential-in-flight.stale-after":              {"11s", "12s"},
	"credential-in-flight.staging-retention":        {"2m", "3m"},
	"credential-in-flight.max-part-bytes":           {"262145", "262146"},
	"credential-in-flight.max-part-count":           {"64", "64"},
	"credential-in-flight.max-revision-bytes":       {"1048576", "2097152"},
	"credential-in-flight.max-aggregate-groups":     {"11", "12"},
	"credential-in-flight.max-details":              {"11", "12"},
	"credential-in-flight.max-string-bytes":         {"11", "12"},
	"redis-usage-queue-retention-seconds":           {"11", "12"},
	"codex.live-media-relay.ice-servers":            {`[{urls: ["stun:a.example"]}]`, `[{urls: ["turn:b.example"], username: u, credential: c}]`},
	"oauth-model-alias":                             {"{my.channel: [{name: m1, alias: a1}]}", "{codex: [{name: m2, alias: a2, fork: true}]}"},
	"payload.default-raw":                           {`[{models: [{name: m1}], params: {a.b: "1"}}]`, `[{models: [{name: m2}], params: {c: "{}"}}]`},
	"payload.override-raw":                          {`[{models: [{name: m1}], params: {a.b: "1"}}]`, `[{models: [{name: m2}], params: {c: "{}"}}]`},
	"payload.replace": {
		"[{models: [{name: m1}], target: {role: user, all: true}, replacements: [{a.b: x}]}]",
		"[{models: [{name: m2}], target: {role: system, positions: [1]}, replacements: [{headers: ''}]}]",
	},
	"xai-api-key":  {"[{api-key: k1, base-url: 'https://a.example', prefix: p1}]", "[{api-key: k2, base-url: 'https://b.example', headers: {x.y: z}}]"},
	"meta-api-key": {"[{api-key: k1, base-url: 'https://a.example', prefix: p1}]", "[{api-key: k2, base-url: 'https://b.example', headers: {x.y: z}}]"},
}

// fillSetting gives every field of value a non-zero value derived from n.
func fillSetting(value reflect.Value, n int) {
	switch value.Kind() {
	case reflect.Pointer:
		value.Set(reflect.New(value.Type().Elem()))
		fillSetting(value.Elem(), n)
	case reflect.Struct:
		for i := 0; i < value.NumField(); i++ {
			if value.Field(i).CanSet() && value.Type().Field(i).Tag.Get("yaml") != "-" {
				fillSetting(value.Field(i), n)
			}
		}
	case reflect.Slice:
		value.Set(reflect.MakeSlice(value.Type(), n, n))
		for i := 0; i < n; i++ {
			fillSetting(value.Index(i), n+i)
		}
	case reflect.Map:
		value.Set(reflect.MakeMap(value.Type()))
		for _, key := range []string{"plain", "dotted.key"} {
			element := reflect.New(value.Type().Elem()).Elem()
			fillSetting(element, n)
			value.SetMapIndex(reflect.ValueOf(key).Convert(value.Type().Key()), element)
		}
	case reflect.Interface:
		value.Set(reflect.ValueOf(fmt.Sprintf("free-%d", n)))
	case reflect.String:
		value.SetString(fmt.Sprintf("value-%d", n))
	case reflect.Bool:
		value.SetBool(n%2 == 1)
	case reflect.Float32, reflect.Float64:
		value.SetFloat(float64(n))
	case reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uint:
		value.SetUint(uint64(n))
	default:
		value.SetInt(int64(n))
	}
}

func settingSample(t *testing.T, setting configSetting, n int) reflect.Value {
	t.Helper()
	value := reflect.New(setting.valueType)
	if sample, ok := settingSamples[setting.path]; ok {
		if err := yaml.Unmarshal([]byte(sample[n-1]), value.Interface()); err != nil {
			t.Fatal(err)
		}
		return value.Elem()
	}
	if setting.path == "plugins.configs" {
		configs := map[string]PluginInstanceConfig{}
		if err := yaml.Unmarshal([]byte(fmt.Sprintf("{my.plugin: {enabled: false, size: %d}, empty: {}}", n)), &configs); err != nil {
			t.Fatal(err)
		}
		return reflect.ValueOf(configs)
	}
	fillSetting(value.Elem(), n)
	return value.Elem()
}

// Every setting, written at every spelling the loader accepts, must save every kind of
// edit so that it loads back, keep the rest of the file, and refuse rather than lose.
func TestEverySettingSavesInEveryLayout(t *testing.T) {
	const unknown = "x-unknown: 1 # keep\n"
	refusable := func(path string) bool { return strings.HasPrefix(path, "credential-in-flight.") }
	for _, setting := range configSettings {
		t.Run(setting.path, func(t *testing.T) {
			t.Parallel()
			write := func(raw, spelling string, value reflect.Value) string {
				var doc, node yaml.Node
				if err := yaml.Unmarshal([]byte(raw), &doc); err != nil {
					t.Fatal(err)
				}
				if err := node.Encode(value.Interface()); err != nil {
					t.Fatal(err)
				}
				setYAMLPath(doc.Content[0], spelling, &node)
				out, err := yaml.Marshal(&doc)
				if err != nil {
					t.Fatal(err)
				}
				return string(out)
			}
			first, second := settingSample(t, setting, 1), settingSample(t, setting, 2)
			layouts := map[string]string{"absent legacy": unknown, "absent v8": "config-version: 8\n" + unknown}
			all := unknown
			for i, spelling := range setting.spellings {
				layouts["at "+spelling] = write(unknown, spelling, first)
				value := first
				if i > 0 {
					value = second
				}
				all = write(all, spelling, value)
				if i > 0 {
					older := unknown
					for _, old := range setting.spellings[i:] {
						older = write(older, old, first)
					}
					layouts["from "+spelling] = older
				}
			}
			layouts["at every spelling"] = all
			for _, family := range v8KeyFamilies {
				if family.old == setting.path {
					migrated, _, _, err := normalizeConfigLayout([]byte(layouts["at "+setting.path]), true)
					if err != nil {
						t.Fatal(err)
					}
					layouts["grouped"] = string(migrated)
				}
			}
			edits := map[string]reflect.Value{"zero": reflect.Zero(setting.valueType), "first": first, "second": second}
			switch setting.valueType.Kind() {
			case reflect.Map:
				edits["empty"] = reflect.MakeMap(setting.valueType)
			case reflect.Slice:
				edits["empty"] = reflect.MakeSlice(setting.valueType, 0, 0)
			case reflect.Pointer:
				edits["pointer to zero"] = reflect.New(setting.valueType.Elem())
			}
			for layout, raw := range layouts {
				loaded, err := ParseConfigBytes([]byte(raw))
				if err != nil {
					t.Fatalf("%s does not load: %v\n%s", layout, err, raw)
				}
				same, _, err := renderConfigSavePatched([]byte(raw), loaded)
				if err != nil || (string(same) != raw && layout != "at every spelling" && !strings.HasPrefix(layout, "from ")) {
					t.Errorf("%s: a save without changes gave %v\n%s\n---\n%s", layout, err, raw, same)
					continue
				}
				for edit, value := range edits {
					name := layout + ", " + edit
					wanted := loaded.CloneForRuntime()
					reflect.ValueOf(wanted).Elem().FieldByIndex(setting.index).Set(value)
					out, _, err := renderConfigSavePatched([]byte(raw), wanted.CloneForRuntime())
					if err != nil {
						if !refusable(setting.path) || edit != "zero" {
							t.Errorf("%s: refused: %v\n%s", name, err, raw)
						}
						continue
					}
					if !strings.Contains(string(out), unknown) {
						t.Errorf("%s: lost the unknown key:\n%s", name, out)
					}
					reloaded, err := ParseConfigBytes(out)
					if err != nil {
						t.Errorf("%s: does not load: %v\n%s", name, err, out)
						continue
					}
					want, errWant := encodeSettings(wanted)
					got, errGot := encodeSettings(reloaded)
					if errWant != nil || errGot != nil {
						t.Fatal(errWant, errGot)
					}
					for _, other := range configSettings {
						if a, b := yamlPath(got, other.path), yamlPath(want, other.path); !other.same(a, b) {
							t.Errorf("%s: %s loads back as %s, want %s:\n%s", name, other.path, marshaled(t, a), marshaled(t, b), out)
						}
					}
					present := slices.DeleteFunc(slices.Clone(setting.spellings), func(spelling string) bool {
						var doc yaml.Node
						return yaml.Unmarshal(out, &doc) != nil || legacyPath(doc.Content[0], spelling) == nil
					})
					if len(present) > 1 {
						t.Errorf("%s: left several spellings %v:\n%s", name, present, out)
					}
					if again, _, errAgain := renderConfigSavePatched(out, wanted); errAgain != nil || string(again) != string(out) {
						t.Errorf("%s: a second save gave %v\n%s\n---\n%s", name, errAgain, out, again)
					}
				}
			}
		})
	}
}

func TestLoadBackCheckRefusesADifferentConfig(t *testing.T) {
	cfg, err := ParseConfigBytes([]byte("debug: true\n"))
	if err != nil {
		t.Fatal(err)
	}
	wanted, err := encodeSettings(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = verifySavedConfig([]byte("debug: false\n"), 1, wanted); err == nil || !strings.Contains(err.Error(), "cannot save debug safely") {
		t.Fatalf("a file that loads back differently was accepted: %v", err)
	}
}
