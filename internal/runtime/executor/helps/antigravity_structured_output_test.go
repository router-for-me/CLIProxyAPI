package helps

import (
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func TestPrepareAntigravityClaudeStructuredOutput_ModelVariants(t *testing.T) {
	payload := []byte(`{"request":{"generationConfig":{"responseSchema":{"type":"object","properties":{"title":{"type":"string"}},"required":["title"]},"responseMimeType":"application/json"},"toolConfig":{"functionCallingConfig":{"mode":"VALIDATED","allowedFunctionNames":["lookup"]}}}}`)

	cases := []struct {
		model       string
		wantConvert bool
	}{
		{model: "claude-opus-5-5", wantConvert: true},
		{model: "claude-opus-5-5-low", wantConvert: true},
		{model: "claude-opus-5-5-medium", wantConvert: true},
		{model: "claude-opus-5-5-high", wantConvert: true},
		{model: "claude-opus-5-5-xhigh", wantConvert: true},
		{model: "claude-opus-5-5-max", wantConvert: true},
		{model: "claude-opus-5-5-reasoning", wantConvert: true},
		{model: "claude-sonnet-5-5", wantConvert: true},
		{model: "claude-sonnet-5-5-low", wantConvert: true},
		{model: "claude-sonnet-5-5-medium", wantConvert: true},
		{model: "claude-sonnet-5-5-high", wantConvert: true},
		{model: "claude-sonnet-5-5-xhigh", wantConvert: true},
		{model: "claude-sonnet-5-5-max", wantConvert: true},
		{model: "claude-sonnet-5-5-reasoning", wantConvert: true},
		{model: "claude-opus-5-5-low-20261001[1m](high)", wantConvert: true},
		{model: "claude-opus-5-5-xhigh-20261001[1m](max)", wantConvert: true},
		{model: "claude-sonnet-5-5-max-20261001", wantConvert: true},
		{model: "claude-opus-5-6", wantConvert: true},
		{model: "claude-opus-5-6-low", wantConvert: true},
		{model: "claude-sonnet-5-6-max", wantConvert: true},
		{model: "claude-opus-5-6-low-20261221[1m](high)", wantConvert: true},
		{model: "opus-5-6", wantConvert: true},
		{model: "sonnet-5-6-max-20261221", wantConvert: true},
		{model: "opus-5-5", wantConvert: true},
		{model: "opus-5-5-xhigh", wantConvert: true},
		{model: "sonnet-5-5-max-20261001", wantConvert: true},
		{model: "fable-5-1", wantConvert: true},
		{model: "fable-5-5-xhigh", wantConvert: true},
		{model: "fable-opus-5-5-high[1m](high)", wantConvert: true},
		{model: "claude-fable-5", wantConvert: true},
		{model: "claude-fable-5-1", wantConvert: true},
		{model: "claude-fable-5-2", wantConvert: true},
		{model: "claude-fable-5.1", wantConvert: true},
		{model: "claude-fable-5-1[1m](high)", wantConvert: true},
		{model: "opus-4-6", wantConvert: false},
		{model: "sonnet-4-6", wantConvert: false},
		{model: "haiku-4-5", wantConvert: false},
		// Bare haiku-5-5 matches claude-haiku-5-5: Haiku models do not rewrite structured output.
		{model: "haiku-5-5", wantConvert: false},
		{model: "claude-opus-5-5-custom", wantConvert: false},
		{model: "claude-opus-5-50-low", wantConvert: false},
		{model: "claude-sonnet-5-50-max", wantConvert: false},
		{model: "claude-opus-5-60-low", wantConvert: false},
		{model: "claude-sonnet-5-6-custom", wantConvert: false},
		{model: "claude-haiku-5-5", wantConvert: false},
		{model: "claude-opus-4-6", wantConvert: false},
		{model: "other/claude-opus-5-5-max", wantConvert: false},
		{model: "other/fable-5-1", wantConvert: false},
		{model: "other/claude-fable-5-1", wantConvert: false},
		{model: "fable-", wantConvert: false},
		{model: "fable", wantConvert: false},
		{model: "claude-fable-", wantConvert: false},
		{model: "claude-fable", wantConvert: false},
	}

	for _, tc := range cases {
		t.Run(tc.model, func(t *testing.T) {
			out, converted := PrepareAntigravityClaudeStructuredOutput(tc.model, payload)
			if converted != tc.wantConvert {
				t.Fatalf("PrepareAntigravityClaudeStructuredOutput(%q) converted = %t, want %t", tc.model, converted, tc.wantConvert)
			}
			if !tc.wantConvert {
				if !ojson.GetBytes(out, "request.generationConfig.responseSchema").Exists() {
					t.Fatalf("expected native responseSchema to remain untouched for %q", tc.model)
				}
				if mode := ojson.GetBytes(out, "request.toolConfig.functionCallingConfig.mode").String(); mode != "VALIDATED" {
					t.Fatalf("tool mode = %q, want VALIDATED untouched for %q", mode, tc.model)
				}
				return
			}
			if ojson.GetBytes(out, "request.generationConfig.responseSchema").Exists() {
				t.Fatalf("expected responseSchema to be stripped for %q", tc.model)
			}
			if ojson.GetBytes(out, "request.generationConfig.responseMimeType").Exists() {
				t.Fatalf("expected responseMimeType to be stripped for %q", tc.model)
			}
			if mode := ojson.GetBytes(out, "request.toolConfig.functionCallingConfig.mode").String(); mode != "AUTO" {
				t.Fatalf("tool mode = %q, want AUTO for %q", mode, tc.model)
			}
			if ojson.GetBytes(out, "request.toolConfig.functionCallingConfig.allowedFunctionNames").Exists() {
				t.Fatalf("expected allowedFunctionNames to be deleted after AUTO downgrade for %q", tc.model)
			}
			sysText := ojson.GetBytes(out, "request.systemInstruction.parts.0.text").String()
			if !strings.Contains(sysText, `"title"`) {
				t.Fatalf("expected structured output instruction containing schema in systemInstruction, got %q", sysText)
			}
		})
	}
}

func TestPrepareAntigravityClaudeStructuredOutput_NormalizesNumericProtoSchemaTypes_Issue8032(t *testing.T) {
	payload := []byte(`{
		"request": {
			"generationConfig": {
				"responseSchema": {
					"type": 6,
					"properties": {
						"title": {"type": 1},
						"tags": {"type": 5, "items": {"type": 1}}
					},
					"required": ["title"]
				},
				"responseMimeType": "application/json"
			}
		}
	}`)

	out, converted := PrepareAntigravityClaudeStructuredOutput("claude-sonnet-5-5", payload)
	if !converted {
		t.Fatalf("expected structured output downgrade for claude-sonnet-5-5")
	}
	sysText := ojson.GetBytes(out, "request.systemInstruction.parts.0.text").String()
	start := strings.Index(sysText, "{")
	end := strings.LastIndex(sysText, "}")
	if start < 0 || end <= start {
		t.Fatalf("expected embedded JSON schema in systemInstruction, got: %s", sysText)
	}
	embedded := ojson.Parse(sysText[start : end+1])
	for _, tc := range []struct {
		path string
		want string
	}{
		{"type", "object"},
		{"properties.title.type", "string"},
		{"properties.tags.type", "array"},
		{"properties.tags.items.type", "string"},
	} {
		got := embedded.Get(tc.path)
		if got.Type != ojson.String || got.String() != tc.want {
			t.Fatalf("embedded schema %s = %s (type %v), want string %q; sysText=%s", tc.path, got.Raw, got.Type, tc.want, sysText)
		}
	}
}

func TestPrepareAntigravityClaudeStructuredOutput_ForcedToolModesNumericAndWhitespace_Issue8872(t *testing.T) {
	cases := []struct {
		name          string
		model         string
		container     string
		callingKey    string
		allowKey      string
		modeRaw       string
		wantDowngrade bool
	}{
		{
			name:          "numeric_validated_4_camel",
			model:         "claude-sonnet-5-5",
			container:     "toolConfig",
			callingKey:    "functionCallingConfig",
			allowKey:      "allowedFunctionNames",
			modeRaw:       "4",
			wantDowngrade: true,
		},
		{
			name:          "numeric_any_2_snake",
			model:         "claude-opus-5-5",
			container:     "tool_config",
			callingKey:    "function_calling_config",
			allowKey:      "allowed_function_names",
			modeRaw:       "2",
			wantDowngrade: true,
		},
		{
			name:          "exact_float_validated_4_0",
			model:         "claude-fable-5-1",
			container:     "toolConfig",
			callingKey:    "functionCallingConfig",
			allowKey:      "allowedFunctionNames",
			modeRaw:       "4.0",
			wantDowngrade: true,
		},
		{
			name:          "exact_float_any_2_0",
			model:         "claude-sonnet-5-5",
			container:     "tool_config",
			callingKey:    "functionCallingConfig",
			allowKey:      "allowedFunctionNames",
			modeRaw:       "2.0",
			wantDowngrade: true,
		},
		{
			name:          "numeric_string_4",
			model:         "claude-sonnet-5-5",
			container:     "toolConfig",
			callingKey:    "functionCallingConfig",
			allowKey:      "allowedFunctionNames",
			modeRaw:       `"4"`,
			wantDowngrade: true,
		},
		{
			name:          "numeric_string_2_snake",
			model:         "claude-opus-5-5",
			container:     "tool_config",
			callingKey:    "function_calling_config",
			allowKey:      "allowed_function_names",
			modeRaw:       `"2"`,
			wantDowngrade: true,
		},
		{
			name:          "whitespace_padded_validated",
			model:         "claude-opus-5-5",
			container:     "tool_config",
			callingKey:    "function_calling_config",
			allowKey:      "allowed_function_names",
			modeRaw:       `" VALIDATED "`,
			wantDowngrade: true,
		},
		{
			name:          "whitespace_padded_any_lowercase",
			model:         "claude-fable-5-1",
			container:     "toolConfig",
			callingKey:    "function_calling_config",
			allowKey:      "allowed_function_names",
			modeRaw:       `" any "`,
			wantDowngrade: true,
		},
		{
			name:          "whitespace_padded_numeric_string_4",
			model:         "claude-sonnet-5-5",
			container:     "toolConfig",
			callingKey:    "functionCallingConfig",
			allowKey:      "allowedFunctionNames",
			modeRaw:       `" 4 "`,
			wantDowngrade: true,
		},
		{
			name:          "control_string_none",
			model:         "claude-sonnet-5-5",
			container:     "toolConfig",
			callingKey:    "functionCallingConfig",
			allowKey:      "allowedFunctionNames",
			modeRaw:       `"NONE"`,
			wantDowngrade: false,
		},
		{
			name:          "control_numeric_none_3",
			model:         "claude-sonnet-5-5",
			container:     "toolConfig",
			callingKey:    "functionCallingConfig",
			allowKey:      "allowedFunctionNames",
			modeRaw:       "3",
			wantDowngrade: false,
		},
		{
			name:          "control_string_auto",
			model:         "claude-sonnet-5-5",
			container:     "toolConfig",
			callingKey:    "functionCallingConfig",
			allowKey:      "allowedFunctionNames",
			modeRaw:       `"AUTO"`,
			wantDowngrade: false,
		},
		{
			name:          "control_numeric_auto_1",
			model:         "claude-sonnet-5-5",
			container:     "toolConfig",
			callingKey:    "functionCallingConfig",
			allowKey:      "allowedFunctionNames",
			modeRaw:       "1",
			wantDowngrade: false,
		},
		{
			name:          "control_non_integer_2_5",
			model:         "claude-sonnet-5-5",
			container:     "toolConfig",
			callingKey:    "functionCallingConfig",
			allowKey:      "allowedFunctionNames",
			modeRaw:       "2.5",
			wantDowngrade: false,
		},
		{
			name:          "control_non_integer_4_5",
			model:         "claude-sonnet-5-5",
			container:     "toolConfig",
			callingKey:    "functionCallingConfig",
			allowKey:      "allowedFunctionNames",
			modeRaw:       "4.5",
			wantDowngrade: false,
		},
		{
			name:          "control_null",
			model:         "claude-sonnet-5-5",
			container:     "toolConfig",
			callingKey:    "functionCallingConfig",
			allowKey:      "allowedFunctionNames",
			modeRaw:       "null",
			wantDowngrade: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			payload := []byte(`{"request":{"generationConfig":{"responseSchema":{"type":"object","properties":{"title":{"type":"string"}},"required":["title"]},"responseMimeType":"application/json"},"` + tc.container + `":{"` + tc.callingKey + `":{"mode":` + tc.modeRaw + `,"` + tc.allowKey + `":["lookup"],"streamFunctionCallArguments":true}}}}`)
			out, converted := PrepareAntigravityClaudeStructuredOutput(tc.model, payload)
			if !converted {
				t.Fatalf("PrepareAntigravityClaudeStructuredOutput(%q) converted = false, want true", tc.model)
			}

			basePath := "request." + tc.container + "." + tc.callingKey
			modeRes := ojson.GetBytes(out, basePath+".mode")
			allowRes := ojson.GetBytes(out, basePath+"."+tc.allowKey)
			if tc.wantDowngrade {
				if modeRes.Type != ojson.String || modeRes.Str != "AUTO" {
					t.Fatalf("mode = %s (type %v), want string \"AUTO\"; out=%s", modeRes.Raw, modeRes.Type, out)
				}
				if allowRes.Exists() {
					t.Fatalf("expected %s to be deleted after AUTO downgrade; out=%s", tc.allowKey, out)
				}
			} else {
				if modeRes.Raw != tc.modeRaw {
					t.Fatalf("mode raw = %s, want untouched %s; out=%s", modeRes.Raw, tc.modeRaw, out)
				}
				if !allowRes.Exists() {
					t.Fatalf("expected %s to remain untouched; out=%s", tc.allowKey, out)
				}
			}
			if !ojson.GetBytes(out, basePath+".streamFunctionCallArguments").Bool() {
				t.Fatalf("expected unrelated streamFunctionCallArguments to remain preserved; out=%s", out)
			}
		})
	}
}
