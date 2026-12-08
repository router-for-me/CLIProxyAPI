package util

import (
	"strings"
	"testing"
)

func TestNormalizeClaudeToolInputSchema(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name: "root anyOf without type",
			input: `{
				"anyOf": [
					{"type":"object","properties":{"a":{"type":"string"}}},
					{"type":"object","properties":{"b":{"type":"integer"}}}
				]
			}`,
			expected: `{
				"type":"object",
				"properties":{
					"a":{"type":"string"},
					"b":{"type":"integer"}
				}
			}`,
		},
		{
			name: "root oneOf keeps nested union",
			input: `{
				"type":"object",
				"properties":{
					"nested":{"oneOf":[{"type":"string"},{"type":"number"}]}
				},
				"oneOf":[
					{"properties":{"a":{"type":"string"}},"required":["a"]},
					{"properties":{"b":{"type":"string"}},"required":["b"]}
				]
			}`,
			expected: `{
				"type":"object",
				"properties":{
					"nested":{"oneOf":[{"type":"string"},{"type":"number"}]},
					"a":{"type":"string"},
					"b":{"type":"string"}
				}
			}`,
		},
		{
			name: "root anyOf drops alternative required fields",
			input: `{
				"type":"object",
				"properties":{"a":{"type":"string"},"b":{"type":"string"}},
				"anyOf":[{"required":["a"]},{"required":["b"]}]
			}`,
			expected: `{
				"type":"object",
				"properties":{"a":{"type":"string"},"b":{"type":"string"}}
			}`,
		},
		{
			name: "root allOf merges properties and required fields",
			input: `{
				"type":"object",
				"properties":{"base":{"type":"boolean"}},
				"required":["base"],
				"allOf":[
					{"type":"object","properties":{"a":{"type":"string"}},"required":["a"]},
					{"properties":{"b":{"type":"integer"}},"required":["a","b"]}
				]
			}`,
			expected: `{
				"type":"object",
				"properties":{
					"base":{"type":"boolean"},
					"a":{"type":"string"},
					"b":{"type":"integer"}
				},
				"required":["base","a","b"]
			}`,
		},
		{
			name: "ordinary object schema",
			input: `{
				"type":"object",
				"properties":{"query":{"type":"string"}},
				"required":["query"],
				"additionalProperties":false
			}`,
			expected: `{
				"type":"object",
				"properties":{"query":{"type":"string"}},
				"required":["query"],
				"additionalProperties":false
			}`,
		},
		{
			name:     "invalid schema",
			input:    `{"type":`,
			expected: `{"type":"object","properties":{}}`,
		},
		{
			name:     "boolean schema",
			input:    `true`,
			expected: `{"type":"object","properties":{}}`,
		},
		{
			name: "root oneOf merges shared discriminator enum values",
			input: `{
				"oneOf":[
					{"type":"object","properties":{"action":{"type":"string","enum":["read"]},"path":{"type":"string"}},"required":["action","path"]},
					{"type":"object","properties":{"action":{"type":"string","enum":["write"]},"content":{"type":"string"}},"required":["action","content"]}
				]
			}`,
			expected: `{
				"type":"object",
				"properties":{
					"action":{"type":"string","enum":["read","write"]},
					"path":{"type":"string"},
					"content":{"type":"string"}
				}
			}`,
		},
		{
			name: "root anyOf deduplicates merged enum values across branches",
			input: `{
				"anyOf":[
					{"type":"object","properties":{"action":{"type":"string","enum":["read","list"]},"level":{"type":"integer","enum":[1,2]}}},
					{"type":"object","properties":{"action":{"type":"string","enum":["list","write"]},"level":{"type":"integer","enum":[2,3]}}}
				]
			}`,
			expected: `{
				"type":"object",
				"properties":{
					"action":{"type":"string","enum":["read","list","write"]},
					"level":{"type":"integer","enum":[1,2,3]}
				}
			}`,
		},
		{
			name: "root oneOf widens enum when later branch is unconstrained",
			input: `{
				"oneOf":[
					{"type":"object","properties":{"mode":{"type":"string","enum":["fast"]}}},
					{"type":"object","properties":{"mode":{"type":"string"}}}
				]
			}`,
			expected: `{
				"type":"object",
				"properties":{
					"mode":{"type":"string"}
				}
			}`,
		},
		{
			name: "root anyOf keeps unconstrained when earlier branch omits enum",
			input: `{
				"anyOf":[
					{"type":"object","properties":{"mode":{"type":"string"}}},
					{"type":"object","properties":{"mode":{"type":"string","enum":["fast"]}}}
				]
			}`,
			expected: `{
				"type":"object",
				"properties":{
					"mode":{"type":"string"}
				}
			}`,
		},
		{
			name: "root oneOf merges shared discriminator const values into enum",
			input: `{
				"oneOf":[
					{"type":"object","properties":{"action":{"type":"string","const":"read"},"path":{"type":"string"}}},
					{"type":"object","properties":{"action":{"type":"string","const":"write"},"content":{"type":"string"}}}
				]
			}`,
			expected: `{
				"type":"object",
				"properties":{
					"action":{"type":"string","enum":["read","write"]},
					"path":{"type":"string"},
					"content":{"type":"string"}
				}
			}`,
		},
		{
			name: "root oneOf widens const when another branch is unconstrained",
			input: `{
				"oneOf":[
					{"type":"object","properties":{"action":{"type":"string","const":"read"}}},
					{"type":"object","properties":{"action":{"type":"string"}}}
				]
			}`,
			expected: `{
				"type":"object",
				"properties":{
					"action":{"type":"string"}
				}
			}`,
		},
		{
			name: "root allOf preserves existing enum constraint",
			input: `{
				"allOf":[
					{"type":"object","properties":{"mode":{"type":"string","enum":["fast"]}}},
					{"type":"object","properties":{"mode":{"type":"string"}}}
				]
			}`,
			expected: `{
				"type":"object",
				"properties":{
					"mode":{"type":"string","enum":["fast"]}
				}
			}`,
		},
		{
			name: "root properties enum is preserved when oneOf branch omits enum",
			input: `{
				"type":"object",
				"properties":{"mode":{"type":"string","enum":["fast","safe"]}},
				"oneOf":[
					{"type":"object","properties":{"mode":{"type":"string","enum":["fast"]},"a":{"type":"string"}}},
					{"type":"object","properties":{"mode":{"type":"string"},"b":{"type":"string"}}}
				]
			}`,
			expected: `{
				"type":"object",
				"properties":{
					"mode":{"type":"string","enum":["fast","safe"]},
					"a":{"type":"string"},
					"b":{"type":"string"}
				}
			}`,
		},
		{
			name: "root typed property applies unioned branch enums when all branches constrain it",
			input: `{
				"type":"object",
				"properties":{"action":{"type":"string"}},
				"oneOf":[
					{"type":"object","properties":{"action":{"enum":["read"]},"path":{"type":"string"}}},
					{"type":"object","properties":{"action":{"enum":["write"]},"content":{"type":"string"}}}
				]
			}`,
			expected: `{
				"type":"object",
				"properties":{
					"action":{"type":"string","enum":["read","write"]},
					"path":{"type":"string"},
					"content":{"type":"string"}
				}
			}`,
		},
		{
			name: "root typed property stays unconstrained when a branch omits that property",
			input: `{
				"type":"object",
				"properties":{"action":{"type":"string"}},
				"oneOf":[
					{"type":"object","properties":{"action":{"enum":["read"]},"path":{"type":"string"}}},
					{"type":"object","properties":{"url":{"type":"string"}}}
				]
			}`,
			expected: `{
				"type":"object",
				"properties":{
					"action":{"type":"string"},
					"path":{"type":"string"},
					"url":{"type":"string"}
				}
			}`,
		},
		{
			name: "root oneOf intersects const and enum within same branch before unioning",
			input: `{
				"oneOf":[
					{"type":"object","properties":{"action":{"type":"string","const":"read","enum":["read","delete"]}}},
					{"type":"object","properties":{"action":{"type":"string","const":"write"}}}
				]
			}`,
			expected: `{
				"type":"object",
				"properties":{
					"action":{"type":"string","enum":["read","write"]}
				}
			}`,
		},
		{
			name: "root oneOf unions differing branch types and drops branch-only restrictions",
			input: `{
				"oneOf":[
					{"type":"object","properties":{"value":{"type":"string","minLength":4,"enum":["read"]}}},
					{"type":"object","properties":{"value":{"type":"integer","enum":[1]}}}
				]
			}`,
			expected: `{
				"type":"object",
				"properties":{
					"value":{"type":["string","integer"],"enum":["read",1]}
				}
			}`,
		},
		{
			name: "root oneOf unions differing branch types in reversed order",
			input: `{
				"oneOf":[
					{"type":"object","properties":{"value":{"type":"integer","enum":[1]}}},
					{"type":"object","properties":{"value":{"type":"string","minLength":4,"enum":["read"]}}}
				]
			}`,
			expected: `{
				"type":"object",
				"properties":{
					"value":{"type":["integer","string"],"enum":[1,"read"]}
				}
			}`,
		},
		{
			name: "root oneOf merges property with boolean true schema symmetrically (object first)",
			input: `{
				"oneOf":[
					{"type":"object","properties":{"mode":{"type":"string","enum":["fast"]}}},
					{"type":"object","properties":{"mode":true}}
				]
			}`,
			expected: `{
				"type":"object",
				"properties":{
					"mode":true
				}
			}`,
		},
		{
			name: "root oneOf merges property with boolean true schema symmetrically (true first)",
			input: `{
				"oneOf":[
					{"type":"object","properties":{"mode":true}},
					{"type":"object","properties":{"mode":{"type":"string","enum":["fast"]}}}
				]
			}`,
			expected: `{
				"type":"object",
				"properties":{
					"mode":true
				}
			}`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			actual := NormalizeClaudeToolInputSchema([]byte(test.input))
			compareJSON(t, test.expected, string(actual))
		})
	}

	t.Run("root oneOf preserves distinct large integer enum values without float64 precision loss", func(t *testing.T) {
		input := `{
			"oneOf":[
				{"type":"object","properties":{"id":{"type":"integer","enum":[9007199254740992]}}},
				{"type":"object","properties":{"id":{"type":"integer","enum":[9007199254740993]}}}
			]
		}`
		actual := string(NormalizeClaudeToolInputSchema([]byte(input)))
		if !strings.Contains(actual, "9007199254740992") || !strings.Contains(actual, "9007199254740993") {
			t.Fatalf("expected both large integer enum values to be preserved, got %s", actual)
		}
		if !strings.Contains(actual, `"enum":[9007199254740992,9007199254740993]`) {
			t.Fatalf("expected exact merged enum array without precision loss, got %s", actual)
		}
	})
}

func TestHasUnsupportedUnicodePropertyEscape(t *testing.T) {
	tests := []struct {
		name    string
		pattern string
		want    bool
	}{
		{
			name:    "Artifact regex with multiple \\p escapes",
			pattern: `^(?!__.*__$)[^\p{Cc}\p{Cf}\p{Zl}\p{Zp}"\./[\]]{1,200}$`,
			want:    true,
		},
		{
			name:    "Uppercase \\P property escape",
			pattern: `^\P{L}+$`,
			want:    true,
		},
		{
			name:    "Escaped backslash before p is literal and safe",
			pattern: `^\\p{Cc}$`,
			want:    false,
		},
		{
			name:    "Three backslashes means literal backslash plus real \\p escape",
			pattern: `^\\\p{Cc}$`,
			want:    true,
		},
		{
			name:    "Four backslashes means two literal backslashes",
			pattern: `^\\\\p{Cc}$`,
			want:    false,
		},
		{
			name:    "Standard hex character pattern",
			pattern: `^[0-9a-f]{32}$`,
			want:    false,
		},
		{
			name:    "Negative lookahead without unicode properties",
			pattern: `^(?!__.*__$).{1,200}$`,
			want:    false,
		},
		{
			name:    "Backreference safe in Python re",
			pattern: `^(a)\1$`,
			want:    false,
		},
		{
			name:    "Octal NUL escape rejected by strict validators",
			pattern: `^[^\0]*$`,
			want:    true,
		},
		{
			name:    "Hex NUL escape is the accepted spelling",
			pattern: `^[^\x00]*$`,
			want:    false,
		},
		{
			name:    "Escaped backslash before zero is literal and safe",
			pattern: `^\\0$`,
			want:    false,
		},
		{
			name:    "Trailing single backslash",
			pattern: `abc\`,
			want:    false,
		},
		{
			name:    "Backslash followed by p without brace",
			pattern: `\p`,
			want:    false,
		},
		{
			name:    "Backslash followed by p and brace without close",
			pattern: `\p{`,
			want:    true,
		},
		{
			name:    "Empty string",
			pattern: ``,
			want:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := HasUnsupportedUnicodePropertyEscape(tt.pattern)
			if got != tt.want {
				t.Errorf("HasUnsupportedUnicodePropertyEscape(%q) = %v, want %v", tt.pattern, got, tt.want)
			}
		})
	}
}
