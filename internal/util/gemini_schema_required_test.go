package util

import (
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func TestDedupeJSONSchemaRequiredVisitsOnlySubschemas(t *testing.T) {
	const raw = `{
		"required":["z","x","z","x"],
		"properties":{"literal.path":{"required":["x","x"],"examples":[{"required":["x","x"]}]}},
		"$defs":{"def":{"anyOf":[{"required":["x","x"]}]}},
		"definitions":{"def":{"oneOf":[{"required":["x","x"]}]}},
		"allOf":[{"items":[{"required":["x","x"]}]}],
		"items":{"additionalProperties":{"required":["x","x"]}},
		"not":{"required":["x",42,"x"]},
		"default":{"required":["x","x"]},
		"const":{"properties":{"a":{"required":["x","x"]}}}
	}`
	got := DedupeJSONSchemaRequired(raw)
	if !ojson.Valid(got) {
		t.Fatalf("invalid JSON after deduplication: %s", got)
	}
	for path, want := range map[string]string{
		"required":                                     `["z","x"]`,
		`properties.literal\.path.required`:            `["x"]`,
		"$defs.def.anyOf.0.required":                   `["x"]`,
		"definitions.def.oneOf.0.required":             `["x"]`,
		"allOf.0.items.0.required":                     `["x"]`,
		"items.additionalProperties.required":          `["x"]`,
		"not.required":                                 `["x",42,"x"]`,
		"default.required":                             `["x","x"]`,
		"const.properties.a.required":                  `["x","x"]`,
		`properties.literal\.path.examples.0.required`: `["x","x"]`,
	} {
		if field := ojson.Get(got, path).Raw; field != want {
			t.Errorf("%s = %s, want %s", path, field, want)
		}
	}
	if repeated := DedupeJSONSchemaRequired(got); repeated != got {
		t.Fatalf("deduplication is not idempotent: %s", repeated)
	}
}
