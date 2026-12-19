package util

import (
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func TestStripDanglingJSONSchemaRefs_CodexAutomationUpdate(t *testing.T) {
	input := `{
  "type": "object",
  "properties": {},
  "oneOf": [
    { "$ref": "#/$defs/__schema0" },
    { "$ref": "#/$defs/__schema3" },
    { "$ref": "#/$defs/__schema21" },
    { "$ref": "#/$defs/__schema24" }
  ],
  "$defs": {}
}`

	got := StripDanglingJSONSchemaRefs(input)
	if !ojson.Valid(got) {
		t.Fatalf("output is not valid JSON: %s", got)
	}
	parsed := ojson.Parse(got)
	if parsed.Get("type").String() != "object" {
		t.Fatalf("type = %q, want object; got=%s", parsed.Get("type").String(), got)
	}
	if !parsed.Get("properties").IsObject() {
		t.Fatalf("properties missing or not object: %s", got)
	}
	if parsed.Get("oneOf").Exists() {
		t.Fatalf("emptied oneOf should be removed: %s", got)
	}
	if parsed.Get("$defs").Exists() {
		t.Fatalf("empty $defs should be removed: %s", got)
	}
}

func TestStripDanglingJSONSchemaRefs_PreservesValidSchemasByteForByte(t *testing.T) {
	cases := []struct {
		name  string
		input string
	}{
		{
			name:  "no refs at all with empty defs",
			input: `{ "type": "object", "properties": { "a": { "type": "string" } }, "$defs": {} }`,
		},
		{
			name:  "valid local $defs ref",
			input: `{"type":"object","properties":{"item":{"$ref":"#/$defs/Item"}},"$defs":{"Item":{"type":"object","properties":{"id":{"type":"string"}}}}}`,
		},
		{
			name:  "valid Draft-07 definitions ref",
			input: `{"type":"object","properties":{"item":{"$ref":"#/definitions/Item"}},"definitions":{"Item":{"type":"string"}}}`,
		},
		{
			name:  "valid JSON Pointer escapes ~1 ~0 ~01 and percent encoding",
			input: `{"type":"object","properties":{"a":{"$ref":"#/$defs/a~1b"},"b":{"$ref":"#/$defs/a~0b"},"c":{"$ref":"#/$defs/a~01b"},"d":{"$ref":"#/$defs/hello%20world"}},"$defs":{"a/b":{"type":"string"},"a~b":{"type":"integer"},"a~1b":{"type":"boolean"},"hello world":{"type":"number"}}}`,
		},
		{
			name:  "valid root self-ref and recursive ref",
			input: `{"type":"object","properties":{"self":{"$ref":"#"},"node":{"$ref":"#/$defs/Node"}},"$defs":{"Node":{"type":"object","properties":{"next":{"$ref":"#/$defs/Node"}}}}}`,
		},
		{
			name:  "valid $anchor, $dynamicAnchor, and Draft-07 fragment $id",
			input: `{"type":"object","properties":{"a":{"$ref":"#myAnchor"},"b":{"$ref":"#legacyAnchor"},"c":{"$ref":"#dynAnchor"}},"$defs":{"A":{"$anchor":"myAnchor","type":"string"},"B":{"$id":"#legacyAnchor","type":"integer"},"C":{"$dynamicAnchor":"dynAnchor","type":"boolean"}}}`,
		},
		{
			name:  "valid full-fragment percent-encoded JSON Pointers",
			input: `{"type":"object","properties":{"a":{"$ref":"#%2F%24defs%2FX"},"b":{"$ref":"#/$defs%2FX"}},"$defs":{"X":{"type":"string"}}}`,
		},
		{
			name:  "valid embedded $id resource scoped ref",
			input: `{"type":"object","properties":{"sub":{"$id":"https://example.com/sub","type":"object","properties":{"x":{"$ref":"#/$defs/Local"}},"$defs":{"Local":{"type":"string"}}}}}`,
		},
		{
			name:  "external URI ref left untouched",
			input: `{"type":"object","properties":{"ext":{"$ref":"https://example.com/common.json#/$defs/Thing"}}}`,
		},
		{
			name:  "property literally named $ref under properties",
			input: `{"type":"object","properties":{"$ref":{"type":"string"}}}`,
		},
		{
			name:  "literal value keywords default const enum example examples untouched",
			input: `{"type":"object","default":{"$ref":"#/$defs/NotARef"},"const":{"$ref":"#/$defs/NotARef"},"enum":[{"$ref":"#/$defs/NotARef"}],"example":{"$ref":"#/$defs/NotARef"},"examples":[{"$ref":"#/$defs/NotARef"}]}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := StripDanglingJSONSchemaRefs(tc.input)
			if got != tc.input {
				t.Fatalf("valid schema mutated:\ngot:  %s\nwant: %s", got, tc.input)
			}
		})
	}
}

func TestStripDanglingJSONSchemaRefs_CombinatorsAndEdgeCases(t *testing.T) {
	t.Run("mixed valid and dangling oneOf preserves valid branch and $defs", func(t *testing.T) {
		input := `{"type":"object","oneOf":[{"$ref":"#/$defs/Valid"},{"$ref":"#/$defs/Missing"}],"$defs":{"Valid":{"type":"object","properties":{"id":{"type":"string"}}}}}`
		got := StripDanglingJSONSchemaRefs(input)
		parsed := ojson.Parse(got)
		if n := parsed.Get("oneOf.#").Int(); n != 1 {
			t.Fatalf("oneOf len = %d, want 1; got=%s", n, got)
		}
		if ref := parsed.Get("oneOf.0.$ref").String(); ref != "#/$defs/Valid" {
			t.Fatalf("oneOf[0].$ref = %q, want #/$defs/Valid; got=%s", ref, got)
		}
		if !parsed.Get("$defs.Valid").Exists() {
			t.Fatalf("$defs.Valid lost: %s", got)
		}
	})

	t.Run("nested combinator emptied by dangling refs drops outer branch", func(t *testing.T) {
		input := `{"anyOf":[{"oneOf":[{"$ref":"#/$defs/Missing"}]},{"type":"string"}],"$defs":{}}`
		got := StripDanglingJSONSchemaRefs(input)
		parsed := ojson.Parse(got)
		if n := parsed.Get("anyOf.#").Int(); n != 1 || parsed.Get("anyOf.0.type").String() != "string" {
			t.Fatalf("unexpected anyOf: %s", got)
		}
		if parsed.Get("$defs").Exists() {
			t.Fatalf("empty $defs should be removed: %s", got)
		}
	})

	t.Run("annotation-only dangling branch in oneOf is dropped while sibling validation branch is kept", func(t *testing.T) {
		input := `{"oneOf":[{"$ref":"#/$defs/Missing","description":"broken"},{"$ref":"#/$defs/Missing2","type":"object","properties":{"id":{"type":"string"}}}]}`
		got := StripDanglingJSONSchemaRefs(input)
		parsed := ojson.Parse(got)
		if n := parsed.Get("oneOf.#").Int(); n != 1 {
			t.Fatalf("oneOf len = %d, want 1; got=%s", n, got)
		}
		if parsed.Get("oneOf.0.$ref").Exists() {
			t.Fatalf("dangling $ref remained on kept branch: %s", got)
		}
		if parsed.Get("oneOf.0.properties.id.type").String() != "string" {
			t.Fatalf("sibling properties lost: %s", got)
		}
	})

	t.Run("dangling not subschema removes not instead of producing unsatisfiable empty not", func(t *testing.T) {
		input := `{"type":"object","not":{"$ref":"#/$defs/Missing"}}`
		got := StripDanglingJSONSchemaRefs(input)
		parsed := ojson.Parse(got)
		if parsed.Get("not").Exists() {
			t.Fatalf("dangling not should be removed: %s", got)
		}
	})

	t.Run("dangling anchor ref is stripped", func(t *testing.T) {
		input := `{"type":"object","properties":{"x":{"$ref":"#missingAnchor"}}}`
		got := StripDanglingJSONSchemaRefs(input)
		parsed := ojson.Parse(got)
		if parsed.Get("properties.x.$ref").Exists() {
			t.Fatalf("dangling anchor ref remained: %s", got)
		}
		if !parsed.Get("properties.x").IsObject() {
			t.Fatalf("properties.x should remain an empty schema object: %s", got)
		}
	})

	t.Run("prefixItems preserves tuple positions and property named $defs is not pruned", func(t *testing.T) {
		input := `{"type":"object","properties":{"$defs":{},"tuple":{"type":"array","prefixItems":[{"$ref":"#/$defs/Missing"},{"type":"string"}]}},"$defs":{}}`
		got := StripDanglingJSONSchemaRefs(input)
		parsed := ojson.Parse(got)
		if !parsed.Get("properties.$defs").IsObject() {
			t.Fatalf("property literally named $defs must not be pruned: %s", got)
		}
		if parsed.Get("$defs").Exists() {
			t.Fatalf("root empty $defs should be pruned: %s", got)
		}
		if n := parsed.Get("properties.tuple.prefixItems.#").Int(); n != 2 {
			t.Fatalf("prefixItems len = %d, want 2 (positions preserved); got=%s", n, got)
		}
		if parsed.Get("properties.tuple.prefixItems.1.type").String() != "string" {
			t.Fatalf("prefixItems[1] shifted: %s", got)
		}
	})

	t.Run("pre-existing empty branch in oneOf is preserved while dangling sibling is dropped", func(t *testing.T) {
		input := `{"oneOf":[{},{"$ref":"#/$defs/Missing"}]}`
		got := StripDanglingJSONSchemaRefs(input)
		parsed := ojson.Parse(got)
		if n := parsed.Get("oneOf.#").Int(); n != 1 {
			t.Fatalf("oneOf len = %d, want 1; got=%s", n, got)
		}
	})

	t.Run("chained dangling ref inside $defs leaves definition as valid empty schema", func(t *testing.T) {
		input := `{"type":"object","properties":{"x":{"$ref":"#/$defs/A"}},"$defs":{"A":{"$ref":"#/$defs/Missing"}}}`
		got := StripDanglingJSONSchemaRefs(input)
		parsed := ojson.Parse(got)
		if parsed.Get("properties.x.$ref").String() != "#/$defs/A" {
			t.Fatalf("valid ref to A lost: %s", got)
		}
		if parsed.Get("$defs.A.$ref").Exists() {
			t.Fatalf("dangling ref inside $defs.A remained: %s", got)
		}
		if !parsed.Get("$defs.A").IsObject() {
			t.Fatalf("$defs.A should remain valid empty schema: %s", got)
		}
	})

	t.Run("does not HTML-escape descriptions and preserves key order via ojson.Doc", func(t *testing.T) {
		input := `{"type":"object","description":"a < b && c > d","oneOf":[{"$ref":"#/$defs/Missing"}],"$defs":{}}`
		got := StripDanglingJSONSchemaRefs(input)
		if got != `{"type":"object","description":"a < b && c > d"}` {
			t.Fatalf("unexpected output: %s", got)
		}
	})

	t.Run("nested $id resource isolates local JSON Pointer and anchor scope", func(t *testing.T) {
		input := `{"type":"object","$defs":{"Outer":{"type":"string"},"A":{"$anchor":"outerAnchor","type":"string"}},"properties":{"sub":{"$id":"https://example.com/sub","type":"object","properties":{"badPtr":{"$ref":"#/$defs/Outer"},"badAnchor":{"$ref":"#outerAnchor"},"goodPtr":{"$ref":"#/$defs/Inner"}},"$defs":{"Inner":{"type":"integer"}}}}}`
		got := StripDanglingJSONSchemaRefs(input)
		parsed := ojson.Parse(got)
		if parsed.Get("properties.sub.properties.badPtr.$ref").Exists() {
			t.Fatalf("embedded $id resource must not fall back to outer $defs: %s", got)
		}
		if parsed.Get("properties.sub.properties.badAnchor.$ref").Exists() {
			t.Fatalf("embedded $id resource must not resolve outer $anchor: %s", got)
		}
		if parsed.Get("properties.sub.properties.goodPtr.$ref").String() != "#/$defs/Inner" {
			t.Fatalf("embedded $id resource local ref lost: %s", got)
		}
	})

	t.Run("revalidates index-based pointers after combinator branch removal for idempotency", func(t *testing.T) {
		input := `{"oneOf":[{"$ref":"#/$defs/Missing"},{"type":"string"}],"properties":{"x":{"$ref":"#/oneOf/1"}}}`
		first := StripDanglingJSONSchemaRefs(input)
		parsed := ojson.Parse(first)
		if parsed.Get("oneOf.#").Int() != 1 || parsed.Get("oneOf.0.type").String() != "string" {
			t.Fatalf("unexpected oneOf: %s", first)
		}
		if parsed.Get("properties.x.$ref").Exists() {
			t.Fatalf("stale #/oneOf/1 ref should be stripped after oneOf[0] removal: %s", first)
		}
		if second := StripDanglingJSONSchemaRefs(first); second != first {
			t.Fatalf("not idempotent:\nfirst:  %s\nsecond: %s", first, second)
		}
	})

	t.Run("root-only dangling ref becomes empty object", func(t *testing.T) {
		got := StripDanglingJSONSchemaRefs(`{"$ref":"#/$defs/Missing"}`)
		if got != `{}` {
			t.Fatalf("root-only dangling ref = %s, want {}", got)
		}
	})

	t.Run("handles special characters in property keys safely with ojson.Escape", func(t *testing.T) {
		input := `{"type":"object","properties":{"a.b*c?d":{"$ref":"#/$defs/Missing","description":"keep"}}}`
		got := StripDanglingJSONSchemaRefs(input)
		parsed := ojson.Parse(got)
		prop := parsed.Get("properties." + ojson.Escape("a.b*c?d"))
		if prop.Get("$ref").Exists() {
			t.Fatalf("dangling $ref under special key not stripped: %s", got)
		}
		if prop.Get("description").String() != "keep" {
			t.Fatalf("sibling description under special key lost: %s", got)
		}
	})
}
