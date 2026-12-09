package util

import (
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
)

// Gemini protojson encodes Schema.type as the enum name (OBJECT, STRING) and
// int64 constraints as decimal strings. AGY's cloudcode function declarations
// use that dialect in FunctionDeclaration.parameters; JSON Schema lowercase
// types unmarshall as TYPE_UNSPECIFIED.
//
// Property names are map keys, not proto fields: they stay as the client sent
// them. AGY native tools look PascalCase because those schemas were generated
// from proto messages; MCP argument objects in the same capture keep keys such
// as "path".

var geminiProtoJSONTypeNames = map[string]string{
	"string":  "STRING",
	"number":  "NUMBER",
	"integer": "INTEGER",
	"boolean": "BOOLEAN",
	"array":   "ARRAY",
	"object":  "OBJECT",
	"null":    "NULL",
}

var geminiProtoJSONTypeByNumber = map[int64]string{
	1: "STRING",
	2: "NUMBER",
	3: "INTEGER",
	4: "BOOLEAN",
	5: "ARRAY",
	6: "OBJECT",
	7: "NULL",
}

var geminiProtoJSONInt64Keywords = map[string]struct{}{
	"minLength":     {},
	"maxLength":     {},
	"minItems":      {},
	"maxItems":      {},
	"minProperties": {},
	"maxProperties": {},
}

var geminiProtoJSONLiteralKeys = map[string]struct{}{
	"default":  {},
	"example":  {},
	"examples": {},
	"const":    {},
	"enum":     {},
}

// EncodeJSONSchemaAsGeminiProtoJSON rewrites a JSON Schema document into the
// protojson Schema dialect AGY sends on Antigravity Gemini function declarations.
// All mutations go through one *ojson.Doc and the document is serialized once at
// the end; it is idempotent and preserves key order.
func EncodeJSONSchemaAsGeminiProtoJSON(jsonStr string) string {
	doc := ojson.NewDocString(jsonStr)
	root := doc.Get("@this")
	if !root.IsObject() {
		return jsonStr
	}
	if !encodeGeminiProtoJSONObject(doc, root, "") {
		return jsonStr
	}
	return doc.String()
}

func encodeGeminiProtoJSONObject(doc *ojson.Doc, node ojson.Result, path string) bool {
	if !node.IsObject() {
		return false
	}
	changed := false
	node.ForEach(func(key, val ojson.Result) bool {
		keyStr := key.String()
		if _, literal := geminiProtoJSONLiteralKeys[keyStr]; literal {
			return true
		}
		childPath := joinGeminiProtoJSONPath(path, keyStr)
		switch keyStr {
		case "type":
			if repl, ok := geminiProtoJSONTypeReplacement(val); ok {
				if err := doc.Set(childPath, repl); err == nil {
					changed = true
				}
			}
		default:
			if _, isInt64 := geminiProtoJSONInt64Keywords[keyStr]; isInt64 {
				if repl, ok := geminiProtoJSONInt64Replacement(val); ok {
					if err := doc.Set(childPath, repl); err == nil {
						changed = true
					}
				}
			}
		}
		switch keyStr {
		case "properties", "patternProperties", "dependentSchemas", "dependencies", "$defs", "definitions":
			if val.IsObject() {
				val.ForEach(func(propKey, propVal ojson.Result) bool {
					if encodeGeminiProtoJSONObject(doc, propVal, joinGeminiProtoJSONPath(childPath, propKey.String())) {
						changed = true
					}
					return true
				})
			}
		case "additionalProperties", "additionalItems", "unevaluatedProperties", "unevaluatedItems",
			"if", "then", "else", "not", "contains", "propertyNames", "contentSchema":
			if encodeGeminiProtoJSONObject(doc, val, childPath) {
				changed = true
			}
		case "items":
			if val.IsObject() {
				if encodeGeminiProtoJSONObject(doc, val, childPath) {
					changed = true
				}
			} else if val.IsArray() {
				val.ForEach(func(index, item ojson.Result) bool {
					if encodeGeminiProtoJSONObject(doc, item, joinGeminiProtoJSONPath(childPath, index.String())) {
						changed = true
					}
					return true
				})
			}
		case "prefixItems", "anyOf", "oneOf", "allOf":
			if val.IsArray() {
				val.ForEach(func(index, item ojson.Result) bool {
					if encodeGeminiProtoJSONObject(doc, item, joinGeminiProtoJSONPath(childPath, index.String())) {
						changed = true
					}
					return true
				})
			}
		default:
			// Recurse into unknown object values so a wrapped schema
			// document ({"schema": {...}}) still encodes. Literal-value
			// keywords are skipped above and never reach here.
			if encodeGeminiProtoJSONObject(doc, val, childPath) {
				changed = true
			}
		}
		return true
	})
	return changed
}

func joinGeminiProtoJSONPath(path, key string) string {
	if path == "" {
		return ojson.Escape(key)
	}
	return path + "." + ojson.Escape(key)
}

func geminiProtoJSONTypeReplacement(val ojson.Result) (string, bool) {
	switch val.Type {
	case ojson.String:
		encoded, ok := geminiProtoJSONTypeNames[strings.ToLower(val.String())]
		if !ok || val.String() == encoded {
			return "", false
		}
		return encoded, true
	case ojson.Number:
		n, err := strconv.ParseInt(val.Raw, 10, 64)
		if err != nil {
			return "", false
		}
		encoded, ok := geminiProtoJSONTypeByNumber[n]
		if !ok {
			return "", false
		}
		return encoded, true
	default:
		return "", false
	}
}

func geminiProtoJSONInt64Replacement(val ojson.Result) (string, bool) {
	if val.Type != ojson.Number {
		return "", false
	}
	n, ok := parseSchemaNonNegativeInt(val.Raw)
	if !ok {
		return "", false
	}
	return strconv.FormatInt(n, 10), true
}
