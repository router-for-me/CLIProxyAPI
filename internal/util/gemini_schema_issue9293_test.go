package util

import (
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func TestNormalizeJSONSchemaNumericConstraintsUppercaseTypes_Issue9293(t *testing.T) {
	input := `{"type":"OBJECT","properties":{"Message":{"type":"STRING"},"Items":{"type":"ARRAY","items":{"type":"INTEGER"}},"Enabled":{"type":"BOOLEAN"},"Ratio":{"type":"NUMBER"},"Empty":{"type":"NULL"}}}`

	check := func(label, got string) {
		t.Helper()
		root := ojson.Parse(got)
		if !root.IsObject() {
			t.Fatalf("%s: result is not an object: %s", label, got)
		}
		for path, want := range map[string]string{
			"type":                        "object",
			"properties.Message.type":     "string",
			"properties.Items.type":       "array",
			"properties.Items.items.type": "integer",
			"properties.Enabled.type":     "boolean",
			"properties.Ratio.type":       "number",
			"properties.Empty.type":       "null",
		} {
			field := root.Get(path)
			if field.Type != ojson.String || field.String() != want {
				t.Errorf("%s: %s = %s, want %q; output=%s", label, path, field.Raw, want, got)
			}
		}
	}

	check("string", NormalizeJSONSchemaNumericConstraints(input))

	doc := ojson.NewDocString(input)
	if !NormalizeJSONSchemaNumericConstraintsDoc(doc, "") {
		t.Fatal("NormalizeJSONSchemaNumericConstraintsDoc reported no change")
	}
	check("doc", doc.String())
}
