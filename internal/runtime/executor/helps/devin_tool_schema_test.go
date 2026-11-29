package helps

import (
	"bytes"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func TestNormalizeDevinCUAToolSchemas_RootOneOf(t *testing.T) {
	original := []byte(`{
		"type":"object",
		"properties":{
			"code":{"type":"string"},
			"completion_summary":{"type":"string"},
			"nested":{"oneOf":[{"type":"string"},{"type":"integer"}]}
		},
		"oneOf":[
			{"type":"object","required":["code"]},
			{"type":"object","required":["completion_summary"]}
		],
		"additionalProperties":false
	}`)
	tools := NormalizeDevinCUAToolSchemas([]DevinTool{{Name: devinCUAJSToolName, Parameters: original}}, "devin/claude-opus-5-5")
	schema := ojson.ParseBytes(tools[0].Parameters)
	if schema.Get("oneOf").Exists() || schema.Get("anyOf").Exists() {
		t.Fatalf("root union survived: %s", tools[0].Parameters)
	}
	if schema.Get("type").String() != "object" ||
		!schema.Get("properties.code").Exists() ||
		!schema.Get("properties.completion_summary").Exists() ||
		!schema.Get("properties.nested.oneOf").Exists() ||
		schema.Get("required").Exists() ||
		!schema.Get("additionalProperties").Exists() || schema.Get("additionalProperties").Bool() {
		t.Fatalf("unexpected folded schema: %s", tools[0].Parameters)
	}
	if !bytes.Contains(original, []byte(`"oneOf"`)) {
		t.Fatal("original schema was mutated")
	}
}

func TestNormalizeDevinCUAToolSchemas_RootAnyOf(t *testing.T) {
	tools := NormalizeDevinCUAToolSchemas([]DevinTool{{Name: devinCUAJSToolName, Parameters: []byte(`{
		"type":"object",
		"anyOf":[
			{"type":"object","properties":{"code":{"type":"string"}},"required":["code"]},
			{"type":"object","properties":{"completion_summary":{"type":"string"}},"required":["completion_summary"]}
		]
	}`)}}, "devin/claude-opus-5-5")
	schema := ojson.ParseBytes(tools[0].Parameters)
	if schema.Get("anyOf").Exists() || !schema.Get("properties.code").Exists() || !schema.Get("properties.completion_summary").Exists() || schema.Get("required").Exists() {
		t.Fatalf("root anyOf was not folded safely: %s", tools[0].Parameters)
	}
}

func TestNormalizeDevinCUAToolSchemas_PreservesUnsupportedUnionShapes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		schema string
	}{
		{
			name: "referenced branches",
			schema: `{
				"type":"object",
				"$defs":{
					"code":{"type":"object","properties":{"code":{"type":"string"}}},
					"summary":{"type":"object","properties":{"completion_summary":{"type":"string"}}}
				},
				"oneOf":[{"$ref":"#/$defs/code"},{"$ref":"#/$defs/summary"}]
			}`,
		},
		{
			name: "overlapping branch properties",
			schema: `{
				"type":"object",
				"oneOf":[
					{"type":"object","properties":{"value":{"type":"string"}}},
					{"type":"object","properties":{"value":{"type":"integer"}}}
				]
			}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := []byte(tc.schema)
			tools := NormalizeDevinCUAToolSchemas([]DevinTool{{Name: devinCUAJSToolName, Parameters: original}}, "devin/claude-opus-5-5")
			if !bytes.Equal(tools[0].Parameters, original) {
				t.Fatalf("unsupported schema changed: %s", tools[0].Parameters)
			}
		})
	}
}

func TestNormalizeDevinCUAToolSchemas_Scope(t *testing.T) {
	schema := []byte(`{"type":"object","properties":{"code":{"type":"string"}},"oneOf":[{"required":["code"]},{"required":["completion_summary"]}]}`)
	for _, tc := range []struct {
		name  string
		tool  string
		model string
	}{
		{name: "unaffected model", tool: devinCUAJSToolName, model: "devin/swe-2"},
		{name: "other tool", tool: "mcp__cua_repl__js_reset", model: "devin/claude-opus-5-5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tools := NormalizeDevinCUAToolSchemas([]DevinTool{{Name: tc.tool, Parameters: append([]byte(nil), schema...)}}, tc.model)
			if !bytes.Equal(tools[0].Parameters, schema) {
				t.Fatalf("out-of-scope schema changed: %s", tools[0].Parameters)
			}
		})
	}
}
