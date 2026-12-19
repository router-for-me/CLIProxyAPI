package util

import (
	"fmt"
	"strings"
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
			name:  "valid Draft-07 same-document absolute $id with fragment anchor",
			input: `{"$schema":"http://json-schema.org/draft-07/schema#","$id":"https://example.com/schema","type":"object","definitions":{"T":{"$id":"https://example.com/schema#Text","type":"string"}},"properties":{"x":{"$ref":"#Text"}}}`,
		},
		{
			name:  "Draft-07 ignores sibling $id alongside $ref",
			input: `{"$schema":"http://json-schema.org/draft-07/schema#","definitions":{"T":{"type":"string"}},"properties":{"x":{"$id":"child","$ref":"#/definitions/T"}}}`,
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
			name:  "draft 2020-12 ignores legacy id keyword on subschema",
			input: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","$defs":{"Text":{"type":"string"}},"properties":{"x":{"id":"field-x","$ref":"#/$defs/Text"}}}`,
		},
		{
			name:  "default dialect without $schema ignores legacy id keyword on subschema",
			input: `{"type":"object","$defs":{"Text":{"type":"string"}},"properties":{"x":{"id":"field-x","$ref":"#/$defs/Text"}}}`,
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

	t.Run("draft-04 dialect honors legacy id resource boundary", func(t *testing.T) {
		input := `{"$schema":"http://json-schema.org/draft-04/schema#","type":"object","definitions":{"Outer":{"type":"string"}},"properties":{"sub":{"id":"https://example.com/sub","type":"object","properties":{"bad":{"$ref":"#/definitions/Outer"},"good":{"$ref":"#/definitions/Inner"}},"definitions":{"Inner":{"type":"integer"}}}}}`
		got := StripDanglingJSONSchemaRefs(input)
		parsed := ojson.Parse(got)
		if parsed.Get("properties.sub.properties.bad.$ref").Exists() {
			t.Fatalf("draft-04 id resource must isolate outer ref: %s", got)
		}
		if parsed.Get("properties.sub.properties.good.$ref").String() != "#/definitions/Inner" {
			t.Fatalf("draft-04 id resource local ref lost: %s", got)
		}
	})

	t.Run("preserves JSON Pointer targets and invalidates dropped targets when compacting combinator arrays", func(t *testing.T) {
		input := `{"$defs":{"C":{"oneOf":[{"$ref":"#/$defs/Missing"},{"type":"object","properties":{"name":{"type":"string"}}},{"type":"integer"}]}},"properties":{"kept":{"$ref":"#/$defs/C/oneOf/1"},"keptNested":{"$ref":"#/$defs/C/oneOf/1/properties/name"},"droppedProp":{"$ref":"#/$defs/C/oneOf/0"},"droppedComb":{"anyOf":[{"$ref":"#/$defs/C/oneOf/0"},{"type":"boolean"}]}}}`
		first := StripDanglingJSONSchemaRefs(input)
		parsed := ojson.Parse(first)
		if parsed.Get("$defs.C.oneOf.#").Int() != 2 || parsed.Get("$defs.C.oneOf.0.properties.name.type").String() != "string" || parsed.Get("$defs.C.oneOf.1.type").String() != "integer" {
			t.Fatalf("unexpected compacted oneOf: %s", first)
		}
		if got := parsed.Get("properties.kept.$ref").String(); got != "#/$defs/C/oneOf/0" {
			t.Fatalf("properties.kept.$ref = %q, want #/$defs/C/oneOf/0; got=%s", got, first)
		}
		if got := parsed.Get("properties.keptNested.$ref").String(); got != "#/$defs/C/oneOf/0/properties/name" {
			t.Fatalf("properties.keptNested.$ref = %q, want #/$defs/C/oneOf/0/properties/name; got=%s", got, first)
		}
		if parsed.Get("properties.droppedProp.$ref").Exists() {
			t.Fatalf("properties.droppedProp.$ref must be stripped instead of retargeting to oneOf[1]: %s", first)
		}
		if parsed.Get("properties.droppedComb.anyOf.#").Int() != 1 || parsed.Get("properties.droppedComb.anyOf.0.type").String() != "boolean" {
			t.Fatalf("dropped combinator branch ref not pruned from anyOf: %s", first)
		}
		if second := StripDanglingJSONSchemaRefs(first); second != first {
			t.Fatalf("not idempotent:\nfirst:  %s\nsecond: %s", first, second)
		}
	})

	t.Run("preserves empty $defs when another valid $ref directly targets #/$defs", func(t *testing.T) {
		input := `{"type":"object","$defs":{},"properties":{"keep":{"$ref":"#/$defs"},"drop":{"$ref":"#/$defs/Missing"}}}`
		got := StripDanglingJSONSchemaRefs(input)
		parsed := ojson.Parse(got)
		if !parsed.Get("$defs").Exists() {
			t.Fatalf("referenced empty $defs must not be pruned: %s", got)
		}
		if parsed.Get("properties.keep.$ref").String() != "#/$defs" {
			t.Fatalf("valid ref to #/$defs lost: %s", got)
		}
		if parsed.Get("properties.drop.$ref").Exists() {
			t.Fatalf("dangling ref not stripped: %s", got)
		}
		if second := StripDanglingJSONSchemaRefs(got); second != got {
			t.Fatalf("not idempotent:\nfirst:  %s\nsecond: %s", got, second)
		}
	})

	t.Run("rewrites percent-encoded index pointers when compacting combinator arrays", func(t *testing.T) {
		input := `{"oneOf":[{"$ref":"#/$defs/Missing"},{"type":"string"},{"type":"boolean"}],"properties":{"x":{"$ref":"#/oneOf/%31"}}}`
		got := StripDanglingJSONSchemaRefs(input)
		parsed := ojson.Parse(got)
		if parsed.Get("properties.x.$ref").String() != "#/oneOf/0" {
			t.Fatalf("percent-encoded index pointer not rewritten: %s", got)
		}
		if parsed.Get("oneOf.0.type").String() != "string" {
			t.Fatalf("compacted oneOf[0] mismatch: %s", got)
		}
	})

	t.Run("completes all queued referenced compactions beyond 16 combinators in one call", func(t *testing.T) {
		var defs, props []string
		for i := 0; i < 20; i++ {
			defs = append(defs, fmt.Sprintf(`"C%d":{"oneOf":[{"$ref":"#/$defs/Missing%d"},{"type":"string"},{"type":"integer"}]}`, i, i))
			props = append(props, fmt.Sprintf(`"p%d":{"$ref":"#/$defs/C%d/oneOf/1"}`, i, i))
		}
		props = append(props, `"trailing":{"$ref":"#/$defs/MissingTrailing"}`)
		input := fmt.Sprintf(`{"type":"object","$defs":{%s},"properties":{%s}}`, strings.Join(defs, ","), strings.Join(props, ","))

		first := StripDanglingJSONSchemaRefs(input)
		parsed := ojson.Parse(first)
		for i := 0; i < 20; i++ {
			if got := parsed.Get(fmt.Sprintf("properties.p%d.$ref", i)).String(); got != fmt.Sprintf("#/$defs/C%d/oneOf/0", i) {
				t.Fatalf("p%d.$ref = %q, want #/$defs/C%d/oneOf/0", i, got, i)
			}
			if n := parsed.Get(fmt.Sprintf("$defs.C%d.oneOf.#", i)).Int(); n != 2 {
				t.Fatalf("C%d.oneOf len = %d, want 2", i, n)
			}
		}
		if parsed.Get("properties.trailing.$ref").Exists() {
			t.Fatalf("trailing dangling ref was not stripped: %s", first)
		}
		if second := StripDanglingJSONSchemaRefs(first); second != first {
			t.Fatalf("not idempotent after 20 referenced compactions")
		}
	})

	t.Run("StripDanglingJSONSchemaRefsDoc edits nested path in place on caller doc", func(t *testing.T) {
		doc := ojson.NewDocString(`{"tools":[{"name":"a","parameters":{"type":"object","properties":{},"oneOf":[{"$ref":"#/$defs/__schema0"}],"$defs":{}}}]}`)
		if !StripDanglingJSONSchemaRefsDoc(doc, "tools.0.parameters") {
			t.Fatalf("expected StripDanglingJSONSchemaRefsDoc to report modification")
		}
		out := doc.String()
		params := ojson.Get(out, "tools.0.parameters")
		if params.Get("oneOf").Exists() || params.Get("$defs").Exists() || params.Get("type").String() != "object" {
			t.Fatalf("nested path not cleaned in place: %s", out)
		}
	})

	t.Run("root-only dangling ref becomes empty object", func(t *testing.T) {
		got := StripDanglingJSONSchemaRefs(`{"$ref":"#/$defs/Missing"}`)
		if got != `{}` {
			t.Fatalf("root-only dangling ref = %s, want {}", got)
		}
	})

	t.Run("handles colon-prefixed property keys without corrupting siblings", func(t *testing.T) {
		input := `{"type":"object","properties":{":x":{"$ref":"#/$defs/Missing"},"x":{"$ref":"#/$defs/A"}},"$defs":{"A":{"type":"string"}}}`
		got := StripDanglingJSONSchemaRefs(input)
		parsed := ojson.Parse(got)
		if parsed.Get("properties." + escapeOJSONSetPathKey(":x") + ".$ref").Exists() {
			t.Fatalf("dangling ref under :x was not deleted: %s", got)
		}
		if ref := parsed.Get("properties.x.$ref").String(); ref != "#/$defs/A" {
			t.Fatalf("sibling properties.x.$ref corrupted = %q, want #/$defs/A; got=%s", ref, got)
		}
	})

	t.Run("rewrites same-document absolute URI pointer and handles unicode-escaped $ref", func(t *testing.T) {
		absInput := `{"$id":"https://example.com/s","$defs":{"C":{"oneOf":[{"$ref":"#/$defs/Missing"},{"type":"string"},{"type":"integer"}]}},"properties":{"x":{"$ref":"https://example.com/s#/$defs/C/oneOf/1"}}}`
		absGot := StripDanglingJSONSchemaRefs(absInput)
		if ref := ojson.Get(absGot, "properties.x.$ref").String(); ref != "https://example.com/s#/$defs/C/oneOf/0" {
			t.Fatalf("same-doc absolute URI ref not rewritten: %q; got=%s", ref, absGot)
		}

		uniInput := `{"type":"object","oneOf":[{"\u0024ref":"#/$defs/Missing"}],"$defs":{}}`
		uniGot := StripDanglingJSONSchemaRefs(uniInput)
		if ojson.Get(uniGot, "oneOf").Exists() || ojson.Get(uniGot, "$defs").Exists() {
			t.Fatalf("unicode-escaped $ref bypassed cleanup: %s", uniGot)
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
