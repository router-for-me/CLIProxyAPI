package config

import (
	"reflect"
	"testing"

	"github.com/MoeForge/moego/json"
	"gopkg.in/yaml.v3"
)

func TestParseConfigAcceptsPlainAndNamedClientAPIKeys(t *testing.T) {
	cfg, err := ParseConfigBytes([]byte(`
access:
  api-keys:
    - plain-key
    - key: named-key
      name: laptop-claude-code
`))
	if err != nil {
		t.Fatalf("ParseConfigBytes: %v", err)
	}
	want := []ClientAPIKey{{Key: "plain-key"}, {Key: "named-key", Name: "laptop-claude-code"}}
	if !reflect.DeepEqual(cfg.APIKeys, want) {
		t.Fatalf("APIKeys = %#v, want %#v", cfg.APIKeys, want)
	}
}

func TestParseConfigRejectsMalformedClientAPIKeys(t *testing.T) {
	cases := map[string]string{
		"sequence entry":      "access:\n  api-keys:\n    - [nested, list]\n",
		"mapping without key": "access:\n  api-keys:\n    - name: orphan\n",
	}
	for name, doc := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseConfigBytes([]byte(doc)); err == nil {
				t.Fatal("ParseConfigBytes accepted a malformed api-keys entry")
			}
		})
	}
}

func TestClientAPIKeysMarshalYAMLKeepsUnnamedKeysScalar(t *testing.T) {
	out, err := yaml.Marshal([]ClientAPIKey{{Key: "plain-a"}, {Key: "named", Name: "ci"}, {Key: "plain-b"}})
	if err != nil {
		t.Fatalf("yaml.Marshal: %v", err)
	}
	want := "- plain-a\n- key: named\n  name: ci\n- plain-b\n"
	if string(out) != want {
		t.Fatalf("yaml = %q, want %q", out, want)
	}
}

func TestClientAPIKeysJSONRoundTripsBothForms(t *testing.T) {
	input := `["plain-key",{"key":"named-key","name":"laptop-claude-code"}]`
	var keys []ClientAPIKey
	if err := json.Unmarshal([]byte(input), &keys); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	want := []ClientAPIKey{{Key: "plain-key"}, {Key: "named-key", Name: "laptop-claude-code"}}
	if !reflect.DeepEqual(keys, want) {
		t.Fatalf("keys = %#v, want %#v", keys, want)
	}
	out, err := json.Marshal(keys)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	if string(out) != input {
		t.Fatalf("json = %s, want %s", out, input)
	}
}
