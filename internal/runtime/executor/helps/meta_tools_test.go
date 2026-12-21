package helps

import (
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func TestInlineMetaToolRefsDocPreservesComplexSchemas(t *testing.T) {
	for name, schema := range map[string]string{
		"root alias":          `{"$ref":"#/$defs/Alias","$defs":{"Alias":{"$ref":"#/$defs/Child"},"Child":{"$id":"child","type":"object","required":["code"]}}}`,
		"embedded resource":   `{"definitions":{"Child":{"$id":"child","properties":{"copy":{"$ref":"#/properties/code"}}}},"properties":{"code":{"type":"string"},"child":{"$ref":"#/definitions/Child"}}}`,
		"anchor":              `{"$defs":{"A":{"$anchor":"value","type":"string"}},"properties":{"a":{"$ref":"#/$defs/A","minLength":5},"b":{"$ref":"#value"}}}`,
		"dynamic anchor":      `{"anyOf":[{"$dynamicAnchor":"node","type":"string"},{"$ref":"#/anyOf/0"}]}`,
		"recursive anchor":    `{"$recursiveAnchor":true,"properties":{"a":{"type":"string"},"b":{"$ref":"#/properties/a"}}}`,
		"dynamic reference":   `{"$defs":{"A":{"$dynamicRef":"#node"}},"$ref":"#/$defs/A"}`,
		"recursive reference": `{"$defs":{"A":{"$recursiveRef":"#"}},"$ref":"#/$defs/A"}`,
	} {
		t.Run(name, func(t *testing.T) {
			doc := ojson.NewDocString(`{"tools":[
				{"type":"function","parameters":` + schema + `},
				{"type":"function","parameters":{"$id":"https://example.com/root","properties":{"tree":{"type":"array","items":{"$ref":"#/properties/tree"}}}}}
			]}`)
			if err := InlineMetaToolRefsDoc(doc); err != nil {
				t.Fatal(err)
			}
			if got := doc.Get("tools.0.parameters").Raw; got != schema {
				t.Fatalf("complex schema changed: %s", got)
			}
			tree := doc.Get("tools.1.parameters.properties.tree")
			if tree.Get("items.type").String() != "array" || tree.Get("items.items.$ref").Exists() {
				t.Fatalf("independent tool cycle was not broken: %s", tree.Raw)
			}
		})
	}
}

func TestInlineMetaToolRefsDocPreservesUnresolvedDefinitions(t *testing.T) {
	for _, tc := range []struct {
		name, definitions, keyword, ref, target string
	}{
		{"boolean", `"$defs":{"Allowed":true}`, "$ref", "#/$defs/Allowed", "$defs.Allowed"},
		{"encoded", `"definitions":{"A B":{"type":"string"}}`, "$ref", "#/definitions/A%20B", "definitions.A B.type"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := ojson.NewDocString(`{"tools":[{"type":"function","parameters":{
				"type":"object",` + tc.definitions + `,
				"properties":{"source":{"type":"string"},"copy":{"$ref":"#/properties/source"},"value":{"` + tc.keyword + `":"` + tc.ref + `"}}
			}}]}`)
			if err := InlineMetaToolRefsDoc(doc); err != nil {
				t.Fatal(err)
			}
			params := doc.Get("tools.0.parameters")
			if params.Get("properties.copy.type").String() != "string" || params.Get("properties.copy.$ref").Exists() {
				t.Fatalf("expected partial expansion: %s", params.Raw)
			}
			if params.Get("properties.value."+tc.keyword).String() != tc.ref || !params.Get(tc.target).Exists() {
				t.Fatalf("unresolved reference or its target was lost: %s", params.Raw)
			}
		})
	}
}

func TestSanitizeMetaWebSearchTools_StripsSearchContentTypesFromWebSearch(t *testing.T) {
	input := []byte(`{
		"model": "muse-spark-1.3",
		"tools": [
			{
				"type": "function",
				"name": "lookup",
				"parameters": {"type": "object"}
			},
			{
				"type": "web_search",
				"external_web_access": true,
				"search_content_types": ["text", "image"]
			},
			{
				"type": "web_search_preview",
				"search_content_types": ["text", "image"]
			},
			{
				"type": "namespace",
				"name": "search_group",
				"tools": [
					{
						"type": "web_search",
						"search_content_types": ["text"]
					}
				]
			}
		]
	}`)

	got := SanitizeMetaWebSearchTools(input)

	// web_search at index 1 must have search_content_types stripped
	tool1 := ojson.GetBytes(got, "tools.1")
	if tool1.Get("type").String() != "web_search" {
		t.Fatalf("tools.1 type = %q, want web_search", tool1.Get("type").String())
	}
	if tool1.Get("search_content_types").Exists() {
		t.Fatalf("tools.1 still has search_content_types: %s", tool1.Raw)
	}
	if !tool1.Get("external_web_access").Bool() {
		t.Fatalf("tools.1 external_web_access was lost: %s", tool1.Raw)
	}

	// web_search_preview at index 2 must retain search_content_types
	tool2 := ojson.GetBytes(got, "tools.2")
	if tool2.Get("type").String() != "web_search_preview" {
		t.Fatalf("tools.2 type = %q, want web_search_preview", tool2.Get("type").String())
	}
	if !tool2.Get("search_content_types").Exists() {
		t.Fatalf("tools.2 search_content_types missing: %s", tool2.Raw)
	}

	// nested web_search in namespace at index 3 must have search_content_types stripped
	nestedTool := ojson.GetBytes(got, "tools.3.tools.0")
	if nestedTool.Get("type").String() != "web_search" {
		t.Fatalf("tools.3.tools.0 type = %q, want web_search", nestedTool.Get("type").String())
	}
	if nestedTool.Get("search_content_types").Exists() {
		t.Fatalf("tools.3.tools.0 still has search_content_types: %s", nestedTool.Raw)
	}

	// function tool at index 0 must be unchanged
	tool0 := ojson.GetBytes(got, "tools.0")
	if tool0.Get("name").String() != "lookup" {
		t.Fatalf("tools.0 name = %q, want lookup", tool0.Get("name").String())
	}
}

func TestSanitizeMetaWebSearchTools_NoToolsOrEmpty(t *testing.T) {
	if got := SanitizeMetaWebSearchTools(nil); len(got) != 0 {
		t.Fatalf("expected empty output for nil input, got %s", got)
	}

	payloadWithoutTools := []byte(`{"model":"muse-spark-1.3","input":"hello"}`)
	if got := SanitizeMetaWebSearchTools(payloadWithoutTools); string(got) != string(payloadWithoutTools) {
		t.Fatalf("expected unmodified payload, got %s", got)
	}
}
