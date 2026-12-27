package gemini

import (
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/signature"
)

const largeInlineDataSize = 20 << 20

var largeInlineDataBenchmarkOutput []byte

func TestConvertGeminiRequestToGeminiReusesLargeNormalizedPayload(t *testing.T) {
	input := largeInlineDataGeminiRequest(true)

	// Assert the reuse invariant with t.Fatal rather than inside testing.Benchmark:
	// a failing benchmark aborts before any iteration completes and yields a zero
	// BenchmarkResult, so AllocedBytesPerOp would report 0 and silently satisfy the
	// allocation check below exactly when the payload is being copied.
	output, _ := ConvertGeminiRequestToGemini("gemini-test", input, false)
	if &output[0] != &input[0] {
		t.Fatal("normalized request should reuse the input payload")
	}
	largeInlineDataBenchmarkOutput = output

	result := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			largeInlineDataBenchmarkOutput, _ = ConvertGeminiRequestToGemini("gemini-test", input, false)
		}
	})

	if result.N == 0 {
		t.Fatal("allocation benchmark did not complete an iteration")
	}
	if allocated := result.AllocedBytesPerOp(); allocated >= 1<<20 {
		t.Fatalf("normalized 20 MiB inlineData request allocated %d bytes/op, want less than 1 MiB", allocated)
	}
}

func BenchmarkConvertGeminiRequestToGeminiLargeInlineData(b *testing.B) {
	for _, test := range []struct {
		name                  string
		includeSafetySettings bool
	}{
		{name: "normalized_passthrough", includeSafetySettings: true},
		{name: "attach_default_safety", includeSafetySettings: false},
	} {
		b.Run(test.name, func(b *testing.B) {
			input := largeInlineDataGeminiRequest(test.includeSafetySettings)
			b.ReportAllocs()
			b.SetBytes(int64(len(input)))
			b.ResetTimer()
			for b.Loop() {
				largeInlineDataBenchmarkOutput, _ = ConvertGeminiRequestToGemini("gemini-test", input, false)
			}
		})
	}
}

func largeInlineDataGeminiRequest(includeSafetySettings bool) []byte {
	prefix := `{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"video/mp4","data":"`
	suffix := `"}}]}]`
	if includeSafetySettings {
		suffix += `,"safetySettings":[]`
	}
	return []byte(prefix + strings.Repeat("A", largeInlineDataSize) + suffix + `}`)
}

func TestBackfillEmptyFunctionResponseNames_Single(t *testing.T) {
	input := []byte(`{
		"contents": [
			{
				"role": "model",
				"parts": [
					{"functionCall": {"name": "Bash", "args": {"cmd": "ls"}}}
				]
			},
			{
				"role": "user",
				"parts": [
					{"functionResponse": {"name": "", "response": {"output": "file1.txt"}}}
				]
			}
		]
	}`)

	out := backfillEmptyFunctionResponseNames(input)

	name := ojson.GetBytesNoCopy(out, "contents.1.parts.0.functionResponse.name").String()
	if name != "Bash" {
		t.Errorf("Expected backfilled name 'Bash', got '%s'", name)
	}
}

func TestBackfillEmptyFunctionResponseNames_Parallel(t *testing.T) {
	input := []byte(`{
		"contents": [
			{
				"role": "model",
				"parts": [
					{"functionCall": {"name": "Read", "args": {"path": "/a"}}},
					{"functionCall": {"name": "Grep", "args": {"pattern": "x"}}}
				]
			},
			{
				"role": "user",
				"parts": [
					{"functionResponse": {"name": "", "response": {"result": "content a"}}},
					{"functionResponse": {"name": "", "response": {"result": "match x"}}}
				]
			}
		]
	}`)

	out := backfillEmptyFunctionResponseNames(input)

	name0 := ojson.GetBytesNoCopy(out, "contents.1.parts.0.functionResponse.name").String()
	name1 := ojson.GetBytesNoCopy(out, "contents.1.parts.1.functionResponse.name").String()
	if name0 != "Read" {
		t.Errorf("Expected first name 'Read', got '%s'", name0)
	}
	if name1 != "Grep" {
		t.Errorf("Expected second name 'Grep', got '%s'", name1)
	}
}

func TestBackfillEmptyFunctionResponseNames_PreservesExisting(t *testing.T) {
	input := []byte(`{
		"contents": [
			{
				"role": "model",
				"parts": [
					{"functionCall": {"name": "Bash", "args": {}}}
				]
			},
			{
				"role": "user",
				"parts": [
					{"functionResponse": {"name": "Bash", "response": {"result": "ok"}}}
				]
			}
		]
	}`)

	out := backfillEmptyFunctionResponseNames(input)

	name := ojson.GetBytesNoCopy(out, "contents.1.parts.0.functionResponse.name").String()
	if name != "Bash" {
		t.Errorf("Expected preserved name 'Bash', got '%s'", name)
	}
}

func TestConvertGeminiRequestToGemini_BackfillsEmptyName(t *testing.T) {
	input := []byte(`{
		"contents": [
			{
				"role": "model",
				"parts": [
					{"functionCall": {"name": "Bash", "args": {"cmd": "ls"}}}
				]
			},
			{
				"role": "user",
				"parts": [
					{"functionResponse": {"name": "", "response": {"output": "file1.txt"}}}
				]
			}
		]
	}`)

	out, _ := ConvertGeminiRequestToGemini("", input, false)

	name := ojson.GetBytesNoCopy(out, "contents.1.parts.0.functionResponse.name").String()
	if name != "Bash" {
		t.Errorf("Expected backfilled name 'Bash', got '%s'", name)
	}
}

func TestBackfillEmptyFunctionResponseNames_MoreResponsesThanCalls(t *testing.T) {
	// Extra responses beyond the call count should not panic and should be left unchanged.
	input := []byte(`{
		"contents": [
			{
				"role": "model",
				"parts": [
					{"functionCall": {"name": "Bash", "args": {}}}
				]
			},
			{
				"role": "user",
				"parts": [
					{"functionResponse": {"name": "", "response": {"result": "ok"}}},
					{"functionResponse": {"name": "", "response": {"result": "extra"}}}
				]
			}
		]
	}`)

	out := backfillEmptyFunctionResponseNames(input)

	name0 := ojson.GetBytesNoCopy(out, "contents.1.parts.0.functionResponse.name").String()
	if name0 != "Bash" {
		t.Errorf("Expected first name 'Bash', got '%s'", name0)
	}
	// Second response has no matching call, should remain empty
	name1 := ojson.GetBytesNoCopy(out, "contents.1.parts.1.functionResponse.name").String()
	if name1 != "" {
		t.Errorf("Expected second name to remain empty, got '%s'", name1)
	}
}

func TestBackfillEmptyFunctionResponseNames_MultipleGroups(t *testing.T) {
	// Two sequential call/response groups should each get correct names.
	input := []byte(`{
		"contents": [
			{
				"role": "model",
				"parts": [
					{"functionCall": {"name": "Read", "args": {}}}
				]
			},
			{
				"role": "user",
				"parts": [
					{"functionResponse": {"name": "", "response": {"result": "content"}}}
				]
			},
			{
				"role": "model",
				"parts": [
					{"functionCall": {"name": "Grep", "args": {}}}
				]
			},
			{
				"role": "user",
				"parts": [
					{"functionResponse": {"name": "", "response": {"result": "match"}}}
				]
			}
		]
	}`)

	out := backfillEmptyFunctionResponseNames(input)

	name0 := ojson.GetBytesNoCopy(out, "contents.1.parts.0.functionResponse.name").String()
	name1 := ojson.GetBytesNoCopy(out, "contents.3.parts.0.functionResponse.name").String()
	if name0 != "Read" {
		t.Errorf("Expected first group name 'Read', got '%s'", name0)
	}
	if name1 != "Grep" {
		t.Errorf("Expected second group name 'Grep', got '%s'", name1)
	}
}

func TestConvertGeminiRequestToGemini_FunctionResponseWithInvalidRoleNormalizesToUser(t *testing.T) {
	inputJSON := []byte(`{
		"contents": [
			{"role": "user", "parts": [{"text": "reminder"}]},
			{"role": "invalid", "parts": [{"functionResponse": {"name": "lookup", "response": {}}}]}
		]
	}`)
	out, _ := ConvertGeminiRequestToGemini("gemini-3-flash", inputJSON, false)
	contents := ojson.GetBytesNoCopy(out, "contents").Array()
	if len(contents) != 2 {
		t.Fatalf("expected 2 contents, got %d", len(contents))
	}
	if got := contents[1].Get("role").String(); got != "user" {
		t.Fatalf("functionResponse invalid role should normalize to user, got %q", got)
	}
}

func TestConvertGeminiRequestToGemini_NormalizesParametersNumericConstraints_Issue7149(t *testing.T) {
	inputJSON := []byte(`{
		"contents": [
			{"role": "user", "parts": [{"text": "run command"}]}
		],
		"tools": [
			{
				"functionDeclarations": [
					{
						"name": "run_command",
						"parameters": {
							"type": "OBJECT",
							"minProperties": "1",
							"maxProperties": "10",
							"properties": {
								"Message": {
									"type": "STRING",
									"minLength": "1",
									"maxLength": "200",
									"enum": ["1", "2"],
									"default": "1",
									"example": "1",
									"examples": ["1", {"minLength": "1"}]
								},
								"Args": {
									"type": "ARRAY",
									"minItems": "1",
									"maxItems": "5",
									"items": {
										"type": "STRING",
										"minLength": "2",
										"maxLength": "50"
									}
								},
								"Filter": {
									"anyOf": [
										{"type": "STRING", "minLength": "3"},
										{"type": "ARRAY", "minItems": "4", "items": {"type": "STRING"}}
									]
								},
								"minLength": {
									"type": "STRING",
									"minLength": "6",
									"default": "6"
								},
								"properties": {
									"type": "STRING",
									"minLength": "7"
								},
								"default": {
									"type": "STRING",
									"minLength": "8",
									"default": "8"
								},
								"a\\b": {
									"type": "STRING",
									"minLength": "11"
								}
							},
							"patternProperties": {
								"^\\d+$": {
									"type": "STRING",
									"maxLength": "12"
								}
							},
							"x-metadata": {
								"minLength": "2",
								"maxItems": "9"
							},
							"schema": {
								"minLength": "10"
							}
						}
					}
				]
			}
		],
		"generationConfig": {
			"responseSchema": {
				"type": "OBJECT",
				"minProperties": "1",
				"properties": {
					"Summary": {
						"type": "STRING",
						"minLength": "5"
					}
				}
			}
		}
	}`)

	out, err := ConvertGeminiRequestToGemini("gemini-2.5-pro", inputJSON, false)
	if err != nil {
		t.Fatalf("ConvertGeminiRequestToGemini returned error: %v", err)
	}

	if ojson.GetBytesNoCopy(out, "tools.0.function_declarations").Exists() {
		t.Fatalf("expected camelCase functionDeclarations to be preserved, got: %s", out)
	}
	decl := ojson.GetBytesNoCopy(out, "tools.0.functionDeclarations.0")
	if decl.Get("parameters").Exists() {
		t.Fatalf("expected parameters to be converted to parametersJsonSchema, got: %s", decl.Raw)
	}
	schema := decl.Get("parametersJsonSchema")
	if !schema.Exists() {
		t.Fatalf("expected parametersJsonSchema to exist, got: %s", decl.Raw)
	}

	numericChecks := []struct {
		path string
		want int64
	}{
		{"minProperties", 1},
		{"maxProperties", 10},
		{"properties.Message.minLength", 1},
		{"properties.Message.maxLength", 200},
		{"properties.Args.minItems", 1},
		{"properties.Args.maxItems", 5},
		{"properties.Args.items.minLength", 2},
		{"properties.Args.items.maxLength", 50},
		{"properties.Filter.anyOf.0.minLength", 3},
		{"properties.Filter.anyOf.1.minItems", 4},
		{"properties.minLength.minLength", 6},
		{"properties.properties.minLength", 7},
		{"properties.default.minLength", 8},
	}
	for _, tc := range numericChecks {
		got := schema.Get(tc.path)
		if got.Type != ojson.Number || got.Int() != tc.want {
			t.Errorf("parametersJsonSchema.%s = %v (type %v), want number %d; schema=%s", tc.path, got.Raw, got.Type, tc.want, schema.Raw)
		}
	}

	stringChecks := []struct {
		path string
		want string
	}{
		{"properties.Message.enum.0", "1"},
		{"properties.Message.enum.1", "2"},
		{"properties.Message.default", "1"},
		{"properties.Message.example", "1"},
		{"properties.Message.examples.0", "1"},
		{"properties.Message.examples.1.minLength", "1"},
		{"properties.minLength.default", "6"},
		{"properties.default.default", "8"},
		{"x-metadata.minLength", "2"},
		{"x-metadata.maxItems", "9"},
		{"schema.minLength", "10"},
	}
	for _, tc := range stringChecks {
		got := schema.Get(tc.path)
		if got.Type != ojson.String || got.String() != tc.want {
			t.Errorf("parametersJsonSchema.%s = %v (type %v), want string %q", tc.path, got.Raw, got.Type, tc.want)
		}
	}
	if got := schema.Get("properties").Map()[`a\b`].Get("minLength"); got.Type != ojson.Number || got.Int() != 11 {
		t.Errorf(`parametersJsonSchema.properties["a\\b"].minLength = %s (type %v), want number 11`, got.Raw, got.Type)
	}
	if _, bogus := schema.Get("properties").Map()["ab"]; bogus {
		t.Errorf(`unexpected fabricated property "ab" in parametersJsonSchema.properties`)
	}
	if got := schema.Get("patternProperties").Map()[`^\d+$`].Get("maxLength"); got.Type != ojson.Number || got.Int() != 12 {
		t.Errorf(`parametersJsonSchema.patternProperties["^\\d+$"].maxLength = %s (type %v), want number 12`, got.Raw, got.Type)
	}

	respSchema := ojson.GetBytesNoCopy(out, "generationConfig.responseJsonSchema")
	if !respSchema.Exists() {
		t.Fatalf("expected generationConfig.responseJsonSchema to exist, got: %s", out)
	}
	if got := respSchema.Get("minProperties"); got.Type != ojson.Number || got.Int() != 1 {
		t.Errorf("responseJsonSchema.minProperties = %v (type %v), want number 1", got.Raw, got.Type)
	}
	if got := respSchema.Get("properties.Summary.minLength"); got.Type != ojson.Number || got.Int() != 5 {
		t.Errorf("responseJsonSchema.properties.Summary.minLength = %v (type %v), want number 5", got.Raw, got.Type)
	}
}

func TestConvertGeminiRequestToGemini_NormalizesNumericProtoSchemaTypes_Issue8032(t *testing.T) {
	inputJSON := []byte(`{
		"contents": [{"role": "user", "parts": [{"text": "hello"}]}],
		"tools": [{
			"functionDeclarations": [{
				"name": "search",
				"parameters": {
					"type": 6,
					"properties": {
						"query": {"type": 1},
						"tags": {"type": 5, "items": {"type": 1}},
						"limit": {"type": 3},
						"verbose": {"type": 4}
					},
					"required": ["query"]
				}
			}]
		}],
		"generationConfig": {
			"responseSchema": {
				"type": 6,
				"properties": {
					"score": {"type": 2},
					"empty": {"type": 7}
				}
			}
		}
	}`)

	out, err := ConvertGeminiRequestToGemini("gemini-3-flash", inputJSON, false)
	if err != nil {
		t.Fatalf("ConvertGeminiRequestToGemini returned error: %v", err)
	}

	if ojson.GetBytesNoCopy(out, "tools.0.function_declarations").Exists() {
		t.Fatalf("expected camelCase functionDeclarations to be preserved, got: %s", out)
	}
	params := ojson.GetBytesNoCopy(out, "tools.0.functionDeclarations.0.parametersJsonSchema")
	for _, tc := range []struct {
		path string
		want string
	}{
		{"type", "object"},
		{"properties.query.type", "string"},
		{"properties.tags.type", "array"},
		{"properties.tags.items.type", "string"},
		{"properties.limit.type", "integer"},
		{"properties.verbose.type", "boolean"},
	} {
		got := params.Get(tc.path)
		if got.Type != ojson.String || got.String() != tc.want {
			t.Errorf("parametersJsonSchema.%s = %s (type %v), want string %q", tc.path, got.Raw, got.Type, tc.want)
		}
	}

	respSchema := ojson.GetBytesNoCopy(out, "generationConfig.responseJsonSchema")
	for _, tc := range []struct {
		path string
		want string
	}{
		{"type", "object"},
		{"properties.score.type", "number"},
		{"properties.empty.type", "null"},
	} {
		got := respSchema.Get(tc.path)
		if got.Type != ojson.String || got.String() != tc.want {
			t.Errorf("responseJsonSchema.%s = %s (type %v), want string %q", tc.path, got.Raw, got.Type, tc.want)
		}
	}

	t.Run("snake_case parameters_json_schema and generation_config response_json_schema", func(t *testing.T) {
		snakeInput := []byte(`{
			"contents": [{"role": "user", "parts": [{"text": "hello"}]}],
			"tools": [{
				"function_declarations": [{
					"name": "search",
					"parameters_json_schema": {
						"type": 6,
						"properties": {
							"tags": {"type": 5, "items": {"type": 1}}
						}
					}
				}]
			}],
			"generation_config": {
				"response_json_schema": {
					"type": 6,
					"properties": {
						"score": {"type": 2}
					}
				}
			}
		}`)
		snakeOut, errSnake := ConvertGeminiRequestToGemini("gemini-3-flash", snakeInput, false)
		if errSnake != nil {
			t.Fatalf("ConvertGeminiRequestToGemini returned error: %v", errSnake)
		}
		snakeParams := ojson.GetBytesNoCopy(snakeOut, "tools.0.function_declarations.0.parameters_json_schema")
		for _, tc := range []struct {
			path string
			want string
		}{
			{"type", "object"},
			{"properties.tags.type", "array"},
			{"properties.tags.items.type", "string"},
		} {
			got := snakeParams.Get(tc.path)
			if got.Type != ojson.String || got.String() != tc.want {
				t.Errorf("parameters_json_schema.%s = %s (type %v), want string %q", tc.path, got.Raw, got.Type, tc.want)
			}
		}
		snakeResp := ojson.GetBytesNoCopy(snakeOut, "generation_config.response_json_schema")
		for _, tc := range []struct {
			path string
			want string
		}{
			{"type", "object"},
			{"properties.score.type", "number"},
		} {
			got := snakeResp.Get(tc.path)
			if got.Type != ojson.String || got.String() != tc.want {
				t.Errorf("generation_config.response_json_schema.%s = %s (type %v), want string %q", tc.path, got.Raw, got.Type, tc.want)
			}
		}
	})

	t.Run("snake_case generation_config response_schema converted to response_json_schema", func(t *testing.T) {
		snakeInput := []byte(`{
			"contents": [{"role": "user", "parts": [{"text": "hello"}]}],
			"generation_config": {
				"response_schema": {
					"type": 6,
					"properties": {
						"title": {"type": 1}
					}
				}
			}
		}`)
		snakeOut, errSnake := ConvertGeminiRequestToGemini("gemini-3-flash", snakeInput, false)
		if errSnake != nil {
			t.Fatalf("ConvertGeminiRequestToGemini returned error: %v", errSnake)
		}
		if ojson.GetBytesNoCopy(snakeOut, "generation_config.response_schema").Exists() {
			t.Fatalf("expected generation_config.response_schema to be replaced by response_json_schema: %s", snakeOut)
		}
		snakeResp := ojson.GetBytesNoCopy(snakeOut, "generation_config.response_json_schema")
		if got := snakeResp.Get("type"); got.Type != ojson.String || got.String() != "object" {
			t.Errorf("generation_config.response_json_schema.type = %s (type %v), want string object", got.Raw, got.Type)
		}
		if got := snakeResp.Get("properties.title.type"); got.Type != ojson.String || got.String() != "string" {
			t.Errorf("generation_config.response_json_schema.properties.title.type = %s (type %v), want string", got.Raw, got.Type)
		}
	})
}

func TestConvertGeminiRequestToGemini_GroupsSplitFunctionResponses(t *testing.T) {
	input := []byte(`{
		"contents": [
			{"role": "user", "parts": [{"text": "call echo 3 times"}]},
			{"role": "model", "parts": [
				{"functionCall": {"id": "call_1", "name": "echo", "args": {"x": "a"}}},
				{"functionCall": {"id": "call_2", "name": "echo", "args": {"x": "b"}}},
				{"functionCall": {"id": "call_3", "name": "echo", "args": {"x": "c"}}}
			]},
			{"role": "user", "parts": [{"functionResponse": {"id": "call_1", "name": "echo", "response": {"result": "res_a"}}}]},
			{"role": "user", "parts": [{"functionResponse": {"id": "call_2", "name": "echo", "response": {"result": "res_b"}}}]},
			{"role": "user", "parts": [{"functionResponse": {"id": "call_3", "name": "echo", "response": {"result": "res_c"}}}]}
		]
	}`)

	out, err := ConvertGeminiRequestToGemini("gemini-4-hydrogen", input, false)
	if err != nil {
		t.Fatalf("ConvertGeminiRequestToGemini returned error: %v", err)
	}
	if errPair := signature.ValidateGeminiFunctionCallPairing(out); errPair != nil {
		t.Fatalf("expected valid pairing after grouping split functionResponses, got: %v\nout=%s", errPair, out)
	}
	contents := ojson.GetBytesNoCopy(out, "contents")
	if got := contents.Get("#").Int(); got != 3 {
		t.Fatalf("contents length = %d, want 3; out=%s", got, out)
	}
	if got := contents.Get("2.parts.#").Int(); got != 3 {
		t.Fatalf("contents[2].parts length = %d, want 3; out=%s", got, out)
	}
	for i, wantID := range []string{"call_1", "call_2", "call_3"} {
		gotID := contents.Get("2.parts").Array()[i].Get("functionResponse.id").String()
		if gotID != wantID {
			t.Fatalf("contents[2].parts[%d].functionResponse.id = %q, want %q", i, gotID, wantID)
		}
	}
}

func TestConvertGeminiRequestToGemini_ReordersOutOfOrderSplitFunctionResponsesAndBackfillsNames(t *testing.T) {
	input := []byte(`{
		"contents": [
			{"role": "user", "parts": [{"text": "run tools"}]},
			{"role": "model", "parts": [
				{"functionCall": {"id": "call_1", "name": "read", "args": {"path": "a"}}},
				{"functionCall": {"id": "call_2", "name": "grep", "args": {"pattern": "b"}}},
				{"functionCall": {"id": "call_3", "name": "bash", "args": {"cmd": "c"}}}
			]},
			{"role": "user", "parts": [{"functionResponse": {"id": "call_3", "name": "", "response": {"result": "r3"}}}]},
			{"role": "user", "parts": [{"text": "intervening reminder"}]},
			{"role": "user", "parts": [
				{"functionResponse": {"id": "call_1", "name": "", "response": {"result": "r1"}}},
				{"text": "sibling user note"}
			]},
			{"role": "function", "parts": [{"functionResponse": {"id": "call_2", "name": "", "response": {"result": "r2"}}}]}
		]
	}`)

	out, err := ConvertGeminiRequestToGemini("gemini-4-neon", input, false)
	if err != nil {
		t.Fatalf("ConvertGeminiRequestToGemini returned error: %v", err)
	}
	if errPair := signature.ValidateGeminiFunctionCallPairing(out); errPair != nil {
		t.Fatalf("expected valid pairing after reordering and backfilling, got: %v\nout=%s", errPair, out)
	}
	contents := ojson.GetBytesNoCopy(out, "contents")
	if got := contents.Get("#").Int(); got != 5 {
		t.Fatalf("contents length = %d, want 5 (user, model, merged responses, reminder, sibling note); out=%s", got, out)
	}
	wantPairs := []struct{ id, name string }{
		{"call_1", "read"},
		{"call_2", "grep"},
		{"call_3", "bash"},
	}
	respParts := contents.Get("2.parts").Array()
	if len(respParts) != 3 {
		t.Fatalf("contents[2].parts length = %d, want 3", len(respParts))
	}
	for i, want := range wantPairs {
		gotID := respParts[i].Get("functionResponse.id").String()
		gotName := respParts[i].Get("functionResponse.name").String()
		if gotID != want.id || gotName != want.name {
			t.Fatalf("contents[2].parts[%d] = (%q, %q), want (%q, %q)", i, gotID, gotName, want.id, want.name)
		}
	}
	if got := contents.Get("3.parts.0.text").String(); got != "intervening reminder" {
		t.Fatalf("contents[3] text = %q, want %q", got, "intervening reminder")
	}
	if got := contents.Get("4.parts.0.text").String(); got != "sibling user note" {
		t.Fatalf("contents[4] text = %q, want %q", got, "sibling user note")
	}
}

func TestConvertGeminiRequestToGemini_PreservesIncompleteFunctionResponsesForValidation(t *testing.T) {
	input := []byte(`{
		"contents": [
			{"role": "user", "parts": [{"text": "call echo 3 times"}]},
			{"role": "model", "parts": [
				{"functionCall": {"id": "call_1", "name": "echo", "args": {"x": "a"}}},
				{"functionCall": {"id": "call_2", "name": "echo", "args": {"x": "b"}}},
				{"functionCall": {"id": "call_3", "name": "echo", "args": {"x": "c"}}}
			]},
			{"role": "user", "parts": [{"functionResponse": {"id": "call_1", "name": "echo", "response": {"result": "res_a"}}}]}
		]
	}`)

	out, err := ConvertGeminiRequestToGemini("gemini-4-neon", input, false)
	if err != nil {
		t.Fatalf("ConvertGeminiRequestToGemini returned error: %v", err)
	}
	errPair := signature.ValidateGeminiFunctionCallPairing(out)
	if errPair == nil || !strings.Contains(errPair.Error(), "functionResponse count 1 does not match pending functionCall count 3") {
		t.Fatalf("expected honest count mismatch error for incomplete history, got: %v\nout=%s", errPair, out)
	}
}

func TestConvertGeminiRequestToGemini_DefersInterveningReminderBeforeSingleFunctionResponseTurn(t *testing.T) {
	input := []byte(`{
		"contents": [
			{"role": "user", "parts": [{"text": "run tools"}]},
			{"role": "model", "parts": [
				{"functionCall": {"id": "call_1", "name": "read", "args": {"path": "a"}}},
				{"functionCall": {"id": "call_2", "name": "grep", "args": {"pattern": "b"}}}
			]},
			{"role": "user", "parts": [{"text": "intervening reminder"}]},
			{"role": "user", "parts": [
				{"functionResponse": {"id": "call_1", "name": "", "response": {"result": "r1"}}},
				{"functionResponse": {"id": "call_2", "name": "   ", "response": {"result": "r2"}}}
			]}
		]
	}`)

	out, err := ConvertGeminiRequestToGemini("gemini-4-neon", input, false)
	if err != nil {
		t.Fatalf("ConvertGeminiRequestToGemini returned error: %v", err)
	}
	if errPair := signature.ValidateGeminiFunctionCallPairing(out); errPair != nil {
		t.Fatalf("expected valid pairing after deferring reminder and backfilling names, got: %v\nout=%s", errPair, out)
	}
	contents := ojson.GetBytesNoCopy(out, "contents")
	if got := contents.Get("#").Int(); got != 4 {
		t.Fatalf("contents length = %d, want 4; out=%s", got, out)
	}
	if got := contents.Get("2.parts.0.functionResponse.name").String(); got != "read" {
		t.Fatalf("contents[2].parts[0].functionResponse.name = %q, want %q", got, "read")
	}
	if got := contents.Get("2.parts.1.functionResponse.name").String(); got != "grep" {
		t.Fatalf("contents[2].parts[1].functionResponse.name = %q, want %q", got, "grep")
	}
	if got := contents.Get("3.parts.0.text").String(); got != "intervening reminder" {
		t.Fatalf("contents[3] text = %q, want %q", got, "intervening reminder")
	}
}

func TestConvertGeminiRequestToGemini_ReordersSingleTurnMixedIDAndNamelessFunctionResponses(t *testing.T) {
	input := []byte(`{
		"contents": [
			{"role": "user", "parts": [{"text": "run tools"}]},
			{"role": "model", "parts": [
				{"functionCall": {"id": "call_1", "name": "read", "args": {"path": "a"}}},
				{"functionCall": {"name": "grep", "args": {"pattern": "b"}}},
				{"functionCall": {"name": "bash", "args": {"cmd": "c"}}}
			]},
			{"role": "user", "parts": [
				{"functionResponse": {"id": "call_1", "name": "read", "response": {"result": "r1"}}},
				{"functionResponse": {"name": "bash", "response": {"result": "r3"}}},
				{"functionResponse": {"name": "grep", "response": {"result": "r2"}}}
			]}
		]
	}`)

	out, err := ConvertGeminiRequestToGemini("gemini-4-neon", input, false)
	if err != nil {
		t.Fatalf("ConvertGeminiRequestToGemini returned error: %v", err)
	}
	if errPair := signature.ValidateGeminiFunctionCallPairing(out); errPair != nil {
		t.Fatalf("expected valid pairing after reordering mixed-ID responses, got: %v\nout=%s", errPair, out)
	}
	respParts := ojson.GetBytesNoCopy(out, "contents.2.parts").Array()
	if len(respParts) != 3 {
		t.Fatalf("contents[2].parts length = %d, want 3", len(respParts))
	}
	for i, wantName := range []string{"read", "grep", "bash"} {
		if gotName := respParts[i].Get("functionResponse.name").String(); gotName != wantName {
			t.Fatalf("contents[2].parts[%d].functionResponse.name = %q, want %q", i, gotName, wantName)
		}
	}
}

func TestConvertGeminiRequestToGemini_ModelWithoutPartsResetsPendingGrouping(t *testing.T) {
	input := []byte(`{
		"contents": [
			{"role": "model", "parts": [
				{"functionCall": {"id": "call_1", "name": "echo", "args": {"x": "a"}}},
				{"functionCall": {"id": "call_2", "name": "echo", "args": {"x": "b"}}}
			]},
			{"role": "user", "parts": [{"functionResponse": {"id": "call_1", "name": "echo", "response": {"result": "res_a"}}}]},
			{"role": "model"},
			{"role": "user", "parts": [{"functionResponse": {"id": "call_2", "name": "echo", "response": {"result": "res_b"}}}]}
		]
	}`)

	if geminiFunctionResponsesNeedGrouping(ojson.GetBytesNoCopy(input, "contents")) {
		t.Fatalf("expected model turn without parts to reset pending state in fast-path check")
	}
}

func TestConvertGeminiRequestToGemini_PreservesExcessSplitResponsesForCountMismatchValidation(t *testing.T) {
	input := []byte(`{
		"contents": [
			{"role": "user", "parts": [{"text": "call echo twice"}]},
			{"role": "model", "parts": [
				{"functionCall": {"id": "call_1", "name": "echo", "args": {"x": "a"}}},
				{"functionCall": {"id": "call_2", "name": "echo", "args": {"x": "b"}}}
			]},
			{"role": "user", "parts": [{"functionResponse": {"id": "call_1", "name": "echo", "response": {"result": "res_a"}}}]},
			{"role": "user", "parts": [
				{"functionResponse": {"id": "call_2", "name": "echo", "response": {"result": "res_b"}}},
				{"functionResponse": {"id": "call_3", "name": "echo", "response": {"result": "res_extra"}}}
			]}
		]
	}`)

	out, err := ConvertGeminiRequestToGemini("gemini-4-neon", input, false)
	if err != nil {
		t.Fatalf("ConvertGeminiRequestToGemini returned error: %v", err)
	}
	errPair := signature.ValidateGeminiFunctionCallPairing(out)
	if errPair == nil || !strings.Contains(errPair.Error(), "functionResponse count 3 does not match pending functionCall count 2") {
		t.Fatalf("expected honest count mismatch error for excess split responses, got: %v\nout=%s", errPair, out)
	}
}

func TestConvertGeminiRequestToGemini_GroupsSnakeCaseSplitFunctionResponses(t *testing.T) {
	input := []byte(`{
		"contents": [
			{"role": "user", "parts": [{"text": "call echo twice"}]},
			{"role": "model", "parts": [
				{"function_call": {"id": "call_1", "name": "echo", "args": {"x": "a"}}},
				{"function_call": {"id": "call_2", "name": "echo", "args": {"x": "b"}}}
			]},
			{"role": "user", "parts": [{"function_response": {"id": "call_2", "name": "echo", "response": {"result": "res_b"}}}]},
			{"role": "user", "parts": [{"function_response": {"id": "call_1", "name": "echo", "response": {"result": "res_a"}}}]}
		]
	}`)

	out, err := ConvertGeminiRequestToGemini("gemini-4-neon", input, false)
	if err != nil {
		t.Fatalf("ConvertGeminiRequestToGemini returned error: %v", err)
	}
	contents := ojson.GetBytesNoCopy(out, "contents")
	if got := contents.Get("#").Int(); got != 3 {
		t.Fatalf("contents length = %d, want 3; out=%s", got, out)
	}
	respParts := contents.Get("2.parts").Array()
	if len(respParts) != 2 {
		t.Fatalf("contents[2].parts length = %d, want 2; out=%s", len(respParts), out)
	}
	if respParts[0].Get("function_response.id").String() != "call_1" || respParts[1].Get("function_response.id").String() != "call_2" {
		t.Fatalf("expected snake_case responses reordered to [call_1, call_2], got %s", contents.Get("2.parts").Raw)
	}
}

func TestConvertGeminiRequestToGemini_BackfillsEmptySnakeCaseFunctionResponseNames(t *testing.T) {
	input := []byte(`{
		"contents": [
			{"role": "user", "parts": [{"text": "run tools"}]},
			{"role": "model", "parts": [
				{"function_call": {"id": "call_1", "name": "read", "args": {"path": "a"}}},
				{"function_call": {"id": "call_2", "name": "grep", "args": {"pattern": "b"}}}
			]},
			{"role": "user", "parts": [{"function_response": {"id": "call_2", "name": "", "response": {"result": "r2"}}}]},
			{"role": "user", "parts": [{"function_response": {"id": "call_1", "name": "   ", "response": {"result": "r1"}}}]}
		]
	}`)

	out, err := ConvertGeminiRequestToGemini("gemini-4-neon", input, false)
	if err != nil {
		t.Fatalf("ConvertGeminiRequestToGemini returned error: %v", err)
	}
	if errPair := signature.ValidateGeminiFunctionCallPairing(out); errPair != nil {
		t.Fatalf("expected valid pairing after grouping and backfilling snake_case responses, got: %v\nout=%s", errPair, out)
	}
	respParts := ojson.GetBytesNoCopy(out, "contents.2.parts").Array()
	if len(respParts) != 2 {
		t.Fatalf("contents[2].parts length = %d, want 2; out=%s", len(respParts), out)
	}
	want := []struct{ id, name string }{
		{"call_1", "read"},
		{"call_2", "grep"},
	}
	for i, tc := range want {
		if respParts[i].Get("functionResponse").Exists() {
			t.Fatalf("contents[2].parts[%d] unexpectedly created camelCase functionResponse: %s", i, respParts[i].Raw)
		}
		gotID := respParts[i].Get("function_response.id").String()
		gotName := respParts[i].Get("function_response.name").String()
		if gotID != tc.id || gotName != tc.name {
			t.Fatalf("contents[2].parts[%d] = (%q, %q), want (%q, %q)", i, gotID, gotName, tc.id, tc.name)
		}
	}

	t.Run("legacy_non_array_parts_backfills_snake_case", func(t *testing.T) {
		legacy := []byte(`{
			"contents": [
				{"role": "model", "parts": {"0": {"function_call": {"id": "call_1", "name": "read", "args": {}}}}},
				{"role": "user", "parts": {"0": {"function_response": {"id": "call_1", "name": "  ", "response": {"result": "ok"}}}}}
			]
		}`)
		got := backfillEmptyFunctionResponseNames(legacy)
		if name := ojson.GetBytesNoCopy(got, "contents.1.parts.0.function_response.name").String(); name != "read" {
			t.Fatalf("legacy snake_case backfill name = %q, want %q; out=%s", name, "read", got)
		}
	})
}

func TestConvertGeminiRequestToGemini_ReordersDuplicateIDParallelFunctionResponsesByName(t *testing.T) {
	cases := []struct {
		name  string
		input string
	}{
		{
			name: "single_turn",
			input: `{
				"contents": [
					{"role": "user", "parts": [{"text": "run tools"}]},
					{"role": "model", "parts": [
						{"functionCall": {"id": "1", "name": "read", "args": {"path": "a"}}},
						{"functionCall": {"id": "1", "name": "grep", "args": {"pattern": "b"}}}
					]},
					{"role": "user", "parts": [
						{"functionResponse": {"id": "1", "name": "grep", "response": {"result": "r2"}}},
						{"functionResponse": {"id": "1", "name": "read", "response": {"result": "r1"}}}
					]}
				]
			}`,
		},
		{
			name: "split_turns",
			input: `{
				"contents": [
					{"role": "user", "parts": [{"text": "run tools"}]},
					{"role": "model", "parts": [
						{"functionCall": {"id": "1", "name": "read", "args": {"path": "a"}}},
						{"functionCall": {"id": "1", "name": "grep", "args": {"pattern": "b"}}}
					]},
					{"role": "user", "parts": [{"functionResponse": {"id": "1", "name": "grep", "response": {"result": "r2"}}}]},
					{"role": "user", "parts": [{"functionResponse": {"id": "1", "name": "read", "response": {"result": "r1"}}}]}
				]
			}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := ConvertGeminiRequestToGemini("gemini-4-neon", []byte(tc.input), false)
			if err != nil {
				t.Fatalf("ConvertGeminiRequestToGemini returned error: %v", err)
			}
			if errPair := signature.ValidateGeminiFunctionCallPairing(out); errPair != nil {
				t.Fatalf("expected valid pairing after reordering duplicate-ID responses by name, got: %v\nout=%s", errPair, out)
			}
			respParts := ojson.GetBytesNoCopy(out, "contents.2.parts").Array()
			if len(respParts) != 2 {
				t.Fatalf("contents[2].parts length = %d, want 2; out=%s", len(respParts), out)
			}
			if respParts[0].Get("functionResponse.name").String() != "read" || respParts[1].Get("functionResponse.name").String() != "grep" {
				t.Fatalf("expected responses ordered [read, grep], got %s", ojson.GetBytesNoCopy(out, "contents.2.parts").Raw)
			}
		})
	}
}

func TestConvertGeminiRequestToGemini_GroupsExcessSplitFunctionResponsesAcrossSeparateTurns(t *testing.T) {
	cases := []struct {
		name  string
		input string
	}{
		{
			name: "trailing_extra_turn",
			input: `{
				"contents": [
					{"role": "user", "parts": [{"text": "call echo twice"}]},
					{"role": "model", "parts": [
						{"functionCall": {"id": "call_1", "name": "echo", "args": {"x": "a"}}},
						{"functionCall": {"id": "call_2", "name": "echo", "args": {"x": "b"}}}
					]},
					{"role": "user", "parts": [{"functionResponse": {"id": "call_1", "name": "echo", "response": {"result": "res_a"}}}]},
					{"role": "user", "parts": [{"functionResponse": {"id": "call_2", "name": "echo", "response": {"result": "res_b"}}}]},
					{"role": "user", "parts": [{"functionResponse": {"id": "call_3", "name": "echo", "response": {"result": "res_extra"}}}]}
				]
			}`,
		},
		{
			name: "leading_extra_turn_with_out_of_order_matches",
			input: `{
				"contents": [
					{"role": "user", "parts": [{"text": "call echo twice"}]},
					{"role": "model", "parts": [
						{"functionCall": {"id": "call_1", "name": "echo", "args": {"x": "a"}}},
						{"functionCall": {"id": "call_2", "name": "echo", "args": {"x": "b"}}}
					]},
					{"role": "user", "parts": [{"functionResponse": {"id": "call_extra", "name": "echo", "response": {"result": "extra"}}}]},
					{"role": "user", "parts": [{"functionResponse": {"id": "call_2", "name": "echo", "response": {"result": "res_b"}}}]},
					{"role": "user", "parts": [{"functionResponse": {"id": "call_1", "name": "echo", "response": {"result": "res_a"}}}]}
				]
			}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := ConvertGeminiRequestToGemini("gemini-4-neon", []byte(tc.input), false)
			if err != nil {
				t.Fatalf("ConvertGeminiRequestToGemini returned error: %v", err)
			}
			contents := ojson.GetBytesNoCopy(out, "contents")
			if got := contents.Get("#").Int(); got != 3 {
				t.Fatalf("contents length = %d, want 3; out=%s", got, out)
			}
			if got := contents.Get("2.parts.#").Int(); got != 3 {
				t.Fatalf("contents[2].parts length = %d, want 3; out=%s", got, out)
			}
			errPair := signature.ValidateGeminiFunctionCallPairing(out)
			if errPair == nil || !strings.Contains(errPair.Error(), "functionResponse count 3 does not match pending functionCall count 2") {
				t.Fatalf("expected count mismatch error 3 vs 2, got: %v\nout=%s", errPair, out)
			}
		})
	}
}

func TestConvertGeminiRequestToGemini_PreservesEmptyContentBoundaryBeforeFunctionResponse(t *testing.T) {
	cases := []struct {
		name  string
		input string
	}{
		{
			name: "empty_parts_array",
			input: `{
				"contents": [
					{"role": "user", "parts": [{"text": "call echo"}]},
					{"role": "model", "parts": [{"functionCall": {"id": "call_1", "name": "echo", "args": {"x": "a"}}}]},
					{"role": "user", "parts": []},
					{"role": "user", "parts": [{"functionResponse": {"id": "call_1", "name": "echo", "response": {"result": "res_a"}}}]}
				]
			}`,
		},
		{
			name: "missing_parts_field",
			input: `{
				"contents": [
					{"role": "user", "parts": [{"text": "call echo"}]},
					{"role": "model", "parts": [{"functionCall": {"id": "call_1", "name": "echo", "args": {"x": "a"}}}]},
					{"role": "user"},
					{"role": "user", "parts": [{"functionResponse": {"id": "call_1", "name": "echo", "response": {"result": "res_a"}}}]}
				]
			}`,
		},
		{
			name: "empty_parts_after_prior_grouped_turn_slow_path",
			input: `{
				"contents": [
					{"role": "user", "parts": [{"text": "first turn"}]},
					{"role": "model", "parts": [
						{"functionCall": {"id": "c1", "name": "echo", "args": {}}},
						{"functionCall": {"id": "c2", "name": "echo", "args": {}}}
					]},
					{"role": "user", "parts": [{"functionResponse": {"id": "c1", "name": "echo", "response": {"ok": true}}}]},
					{"role": "user", "parts": [{"functionResponse": {"id": "c2", "name": "echo", "response": {"ok": true}}}]},
					{"role": "model", "parts": [{"functionCall": {"id": "c3", "name": "echo", "args": {}}}]},
					{"role": "user", "parts": []},
					{"role": "user", "parts": [{"functionResponse": {"id": "c3", "name": "echo", "response": {"ok": true}}}]}
				]
			}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := ConvertGeminiRequestToGemini("gemini-4-neon", []byte(tc.input), false)
			if err != nil {
				t.Fatalf("ConvertGeminiRequestToGemini returned error: %v", err)
			}
			errPair := signature.ValidateGeminiFunctionCallPairing(out)
			if errPair == nil || !strings.Contains(errPair.Error(), "content appears before 1 pending functionResponse part(s)") {
				t.Fatalf("expected empty content boundary error to be preserved, got: %v\nout=%s", errPair, out)
			}
		})
	}
}

func TestConvertGeminiRequestToGemini_PreservesInvalidFunctionCallInNonModelTurn(t *testing.T) {
	cases := []struct {
		name    string
		input   string
		wantErr string
	}{
		{
			name: "interleaved_function_call_and_response_in_user_turn",
			input: `{
				"contents": [
					{"role": "user", "parts": [{"text": "call echo"}]},
					{"role": "model", "parts": [{"functionCall": {"id": "call_1", "name": "echo", "args": {"x": "a"}}}]},
					{"role": "user", "parts": [
						{"functionResponse": {"id": "call_1", "name": "echo", "response": {"result": "res_a"}}},
						{"functionCall": {"id": "call_2", "name": "echo", "args": {"x": "b"}}}
					]}
				]
			}`,
			wantErr: "functionCall and functionResponse parts must not be interleaved in the same content",
		},
		{
			name: "user_turn_with_function_call_before_pending_response",
			input: `{
				"contents": [
					{"role": "user", "parts": [{"text": "call echo"}]},
					{"role": "model", "parts": [{"functionCall": {"id": "call_1", "name": "echo", "args": {"x": "a"}}}]},
					{"role": "user", "parts": [{"functionCall": {"id": "call_2", "name": "echo", "args": {"x": "b"}}}]},
					{"role": "user", "parts": [{"functionResponse": {"id": "call_1", "name": "echo", "response": {"result": "res_a"}}}]}
				]
			}`,
			wantErr: "functionCall appears before 1 pending functionResponse part(s)",
		},
		{
			name: "interleaved_user_turn_after_prior_grouped_turn_slow_path",
			input: `{
				"contents": [
					{"role": "user", "parts": [{"text": "first turn"}]},
					{"role": "model", "parts": [
						{"functionCall": {"id": "c1", "name": "echo", "args": {}}},
						{"functionCall": {"id": "c2", "name": "echo", "args": {}}}
					]},
					{"role": "user", "parts": [{"functionResponse": {"id": "c1", "name": "echo", "response": {"ok": 1}}}]},
					{"role": "user", "parts": [{"functionResponse": {"id": "c2", "name": "echo", "response": {"ok": 2}}}]},
					{"role": "model", "parts": [{"functionCall": {"id": "c3", "name": "echo", "args": {}}}]},
					{"role": "user", "parts": [
						{"functionResponse": {"id": "c3", "name": "echo", "response": {"ok": 3}}},
						{"functionCall": {"id": "c4", "name": "echo", "args": {}}}
					]}
				]
			}`,
			wantErr: "functionCall and functionResponse parts must not be interleaved in the same content",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := ConvertGeminiRequestToGemini("gemini-4-neon", []byte(tc.input), false)
			if err != nil {
				t.Fatalf("ConvertGeminiRequestToGemini returned error: %v", err)
			}
			errPair := signature.ValidateGeminiFunctionCallPairing(out)
			if errPair == nil || !strings.Contains(errPair.Error(), tc.wantErr) {
				t.Fatalf("expected pairing error containing %q, got: %v\nout=%s", tc.wantErr, errPair, out)
			}
		})
	}
}

func TestConvertGeminiRequestToGemini_NullResponseSchema_Issue8767(t *testing.T) {
	t.Run("null responseSchema preserves and normalizes responseJsonSchema", func(t *testing.T) {
		input := []byte(`{
			"contents": [{"role": "user", "parts": [{"text": "hello"}]}],
			"generationConfig": {
				"responseSchema": null,
				"responseJsonSchema": {
					"type": 6,
					"properties": {
						"answer": {"type": 1, "minLength": "3"}
					}
				}
			}
		}`)

		out, err := ConvertGeminiRequestToGemini("gemini-3-flash", input, false)
		if err != nil {
			t.Fatalf("ConvertGeminiRequestToGemini returned error: %v", err)
		}
		if ojson.GetBytesNoCopy(out, "generationConfig.responseSchema").Exists() {
			t.Fatalf("expected generationConfig.responseSchema to be deleted, got: %s", out)
		}
		respSchema := ojson.GetBytesNoCopy(out, "generationConfig.responseJsonSchema")
		if !respSchema.IsObject() {
			t.Fatalf("expected generationConfig.responseJsonSchema to remain a JSON object, got raw=%s out=%s", respSchema.Raw, out)
		}
		if got := respSchema.Get("type"); got.Type != ojson.String || got.String() != "object" {
			t.Errorf("responseJsonSchema.type = %s (type %v), want string object", got.Raw, got.Type)
		}
		if got := respSchema.Get("properties.answer.type"); got.Type != ojson.String || got.String() != "string" {
			t.Errorf("responseJsonSchema.properties.answer.type = %s (type %v), want string", got.Raw, got.Type)
		}
		if got := respSchema.Get("properties.answer.minLength"); got.Type != ojson.Number || got.Int() != 3 {
			t.Errorf("responseJsonSchema.properties.answer.minLength = %s (type %v), want number 3", got.Raw, got.Type)
		}
	})

	t.Run("null responseSchema alone is deleted without creating null responseJsonSchema", func(t *testing.T) {
		input := []byte(`{
			"contents": [{"role": "user", "parts": [{"text": "hello"}]}],
			"generationConfig": {
				"responseSchema": null
			}
		}`)

		out, err := ConvertGeminiRequestToGemini("gemini-3-flash", input, false)
		if err != nil {
			t.Fatalf("ConvertGeminiRequestToGemini returned error: %v", err)
		}
		if ojson.GetBytesNoCopy(out, "generationConfig.responseSchema").Exists() {
			t.Fatalf("expected generationConfig.responseSchema to be deleted, got: %s", out)
		}
		if ojson.GetBytesNoCopy(out, "generationConfig.responseJsonSchema").Exists() {
			t.Fatalf("expected generationConfig.responseJsonSchema not to be created, got: %s", out)
		}
	})

	t.Run("null responseSchema falls through to valid response_schema", func(t *testing.T) {
		input := []byte(`{
			"contents": [{"role": "user", "parts": [{"text": "hello"}]}],
			"generationConfig": {
				"responseSchema": null,
				"response_schema": {
					"type": 6,
					"properties": {
						"title": {"type": 1}
					}
				}
			}
		}`)

		out, err := ConvertGeminiRequestToGemini("gemini-3-flash", input, false)
		if err != nil {
			t.Fatalf("ConvertGeminiRequestToGemini returned error: %v", err)
		}
		if ojson.GetBytesNoCopy(out, "generationConfig.responseSchema").Exists() {
			t.Fatalf("expected generationConfig.responseSchema to be deleted, got: %s", out)
		}
		if ojson.GetBytesNoCopy(out, "generationConfig.response_schema").Exists() {
			t.Fatalf("expected generationConfig.response_schema to be deleted, got: %s", out)
		}
		respSchema := ojson.GetBytesNoCopy(out, "generationConfig.responseJsonSchema")
		if !respSchema.IsObject() {
			t.Fatalf("expected generationConfig.responseJsonSchema object, got raw=%s out=%s", respSchema.Raw, out)
		}
		if got := respSchema.Get("properties.title.type"); got.Type != ojson.String || got.String() != "string" {
			t.Errorf("responseJsonSchema.properties.title.type = %s (type %v), want string", got.Raw, got.Type)
		}
	})

	t.Run("null response_schema in generationConfig preserves responseJsonSchema", func(t *testing.T) {
		input := []byte(`{
			"contents": [{"role": "user", "parts": [{"text": "hello"}]}],
			"generationConfig": {
				"response_schema": null,
				"responseJsonSchema": {
					"type": 6,
					"properties": {
						"ok": {"type": 4}
					}
				}
			}
		}`)

		out, err := ConvertGeminiRequestToGemini("gemini-3-flash", input, false)
		if err != nil {
			t.Fatalf("ConvertGeminiRequestToGemini returned error: %v", err)
		}
		if ojson.GetBytesNoCopy(out, "generationConfig.response_schema").Exists() {
			t.Fatalf("expected generationConfig.response_schema to be deleted, got: %s", out)
		}
		respSchema := ojson.GetBytesNoCopy(out, "generationConfig.responseJsonSchema")
		if !respSchema.IsObject() {
			t.Fatalf("expected generationConfig.responseJsonSchema object, got raw=%s out=%s", respSchema.Raw, out)
		}
		if got := respSchema.Get("properties.ok.type"); got.Type != ojson.String || got.String() != "boolean" {
			t.Errorf("responseJsonSchema.properties.ok.type = %s (type %v), want boolean", got.Raw, got.Type)
		}
	})

	t.Run("snake_case generation_config null response_schema preserves response_json_schema", func(t *testing.T) {
		input := []byte(`{
			"contents": [{"role": "user", "parts": [{"text": "hello"}]}],
			"generation_config": {
				"response_schema": null,
				"response_json_schema": {
					"type": 6,
					"properties": {
						"score": {"type": 2}
					}
				}
			}
		}`)

		out, err := ConvertGeminiRequestToGemini("gemini-3-flash", input, false)
		if err != nil {
			t.Fatalf("ConvertGeminiRequestToGemini returned error: %v", err)
		}
		if ojson.GetBytesNoCopy(out, "generation_config.response_schema").Exists() {
			t.Fatalf("expected generation_config.response_schema to be deleted, got: %s", out)
		}
		respSchema := ojson.GetBytesNoCopy(out, "generation_config.response_json_schema")
		if !respSchema.IsObject() {
			t.Fatalf("expected generation_config.response_json_schema object, got raw=%s out=%s", respSchema.Raw, out)
		}
		if got := respSchema.Get("properties.score.type"); got.Type != ojson.String || got.String() != "number" {
			t.Errorf("response_json_schema.properties.score.type = %s (type %v), want number", got.Raw, got.Type)
		}
	})

	t.Run("snake_case generation_config null responseSchema preserves response_json_schema", func(t *testing.T) {
		input := []byte(`{
			"contents": [{"role": "user", "parts": [{"text": "hello"}]}],
			"generation_config": {
				"responseSchema": null,
				"response_json_schema": {
					"type": 6,
					"properties": {
						"count": {"type": 3}
					}
				}
			}
		}`)

		out, err := ConvertGeminiRequestToGemini("gemini-3-flash", input, false)
		if err != nil {
			t.Fatalf("ConvertGeminiRequestToGemini returned error: %v", err)
		}
		if ojson.GetBytesNoCopy(out, "generation_config.responseSchema").Exists() {
			t.Fatalf("expected generation_config.responseSchema to be deleted, got: %s", out)
		}
		respSchema := ojson.GetBytesNoCopy(out, "generation_config.response_json_schema")
		if !respSchema.IsObject() {
			t.Fatalf("expected generation_config.response_json_schema object, got raw=%s out=%s", respSchema.Raw, out)
		}
		if got := respSchema.Get("properties.count.type"); got.Type != ojson.String || got.String() != "integer" {
			t.Errorf("response_json_schema.properties.count.type = %s (type %v), want integer", got.Raw, got.Type)
		}
	})

	t.Run("null responseJsonSchema does not shadow response_json_schema normalization", func(t *testing.T) {
		input := []byte(`{
			"contents": [{"role": "user", "parts": [{"text": "hello"}]}],
			"generationConfig": {
				"responseJsonSchema": null,
				"response_json_schema": {
					"type": 6,
					"properties": {
						"name": {"type": 1}
					}
				}
			}
		}`)

		out, err := ConvertGeminiRequestToGemini("gemini-3-flash", input, false)
		if err != nil {
			t.Fatalf("ConvertGeminiRequestToGemini returned error: %v", err)
		}
		respSchema := ojson.GetBytesNoCopy(out, "generationConfig.response_json_schema")
		if got := respSchema.Get("type"); got.Type != ojson.String || got.String() != "object" {
			t.Errorf("response_json_schema.type = %s (type %v), want string object", got.Raw, got.Type)
		}
		if got := respSchema.Get("properties.name.type"); got.Type != ojson.String || got.String() != "string" {
			t.Errorf("response_json_schema.properties.name.type = %s (type %v), want string", got.Raw, got.Type)
		}
	})

	t.Run("non-object responseSchema is deleted without overwriting valid responseJsonSchema", func(t *testing.T) {
		input := []byte(`{
			"contents": [{"role": "user", "parts": [{"text": "hello"}]}],
			"generationConfig": {
				"responseSchema": "invalid",
				"responseJsonSchema": {
					"type": "object",
					"properties": {
						"answer": {"type": "string", "minLength": "2"}
					}
				}
			}
		}`)

		out, err := ConvertGeminiRequestToGemini("gemini-3-flash", input, false)
		if err != nil {
			t.Fatalf("ConvertGeminiRequestToGemini returned error: %v", err)
		}
		if ojson.GetBytesNoCopy(out, "generationConfig.responseSchema").Exists() {
			t.Fatalf("expected generationConfig.responseSchema to be deleted, got: %s", out)
		}
		respSchema := ojson.GetBytesNoCopy(out, "generationConfig.responseJsonSchema")
		if !respSchema.IsObject() {
			t.Fatalf("expected generationConfig.responseJsonSchema to remain object, got raw=%s out=%s", respSchema.Raw, out)
		}
		if got := respSchema.Get("properties.answer.minLength"); got.Type != ojson.Number || got.Int() != 2 {
			t.Errorf("responseJsonSchema.properties.answer.minLength = %s (type %v), want number 2", got.Raw, got.Type)
		}
	})

	t.Run("valid responseSchema object deletes coexisting null response_schema", func(t *testing.T) {
		input := []byte(`{
			"contents": [{"role": "user", "parts": [{"text": "hello"}]}],
			"generationConfig": {
				"responseSchema": {
					"type": 6,
					"properties": {
						"summary": {"type": 1}
					}
				},
				"response_schema": null
			}
		}`)

		out, err := ConvertGeminiRequestToGemini("gemini-3-flash", input, false)
		if err != nil {
			t.Fatalf("ConvertGeminiRequestToGemini returned error: %v", err)
		}
		if ojson.GetBytesNoCopy(out, "generationConfig.responseSchema").Exists() {
			t.Fatalf("expected generationConfig.responseSchema to be deleted, got: %s", out)
		}
		if ojson.GetBytesNoCopy(out, "generationConfig.response_schema").Exists() {
			t.Fatalf("expected generationConfig.response_schema to be deleted, got: %s", out)
		}
		respSchema := ojson.GetBytesNoCopy(out, "generationConfig.responseJsonSchema")
		if !respSchema.IsObject() {
			t.Fatalf("expected generationConfig.responseJsonSchema object, got raw=%s out=%s", respSchema.Raw, out)
		}
		if got := respSchema.Get("properties.summary.type"); got.Type != ojson.String || got.String() != "string" {
			t.Errorf("responseJsonSchema.properties.summary.type = %s (type %v), want string", got.Raw, got.Type)
		}
	})
}

func TestBackfillEmptyFunctionResponseNames_IgnoresNullAndNonObjectFunctionResponse(t *testing.T) {
	t.Run("null_functionResponse_does_not_shift_response_index_or_mutate_text_part", func(t *testing.T) {
		input := []byte(`{
			"contents": [
				{
					"role": "model",
					"parts": [
						{"functionCall": {"name": "Read", "args": {"path": "/a"}}},
						{"functionCall": {"name": "Grep", "args": {"pattern": "x"}}}
					]
				},
				{
					"role": "user",
					"parts": [
						{"text": "note", "functionResponse": null},
						{"functionResponse": {"name": "", "response": {"result": "a"}}},
						{"functionResponse": {"name": "", "response": {"result": "b"}}}
					]
				}
			]
		}`)

		needsBackfill, excess := geminiFunctionResponseNamesNeedBackfill(ojson.GetBytesNoCopy(input, "contents"))
		if !needsBackfill || len(excess) != 0 {
			t.Fatalf("geminiFunctionResponseNamesNeedBackfill() = (%v, %v), want (true, [])", needsBackfill, excess)
		}

		out := backfillEmptyFunctionResponseNames(input)

		nullField := ojson.GetBytesNoCopy(out, "contents.1.parts.0.functionResponse")
		if nullField.Type != ojson.Null || nullField.Raw != "null" {
			t.Fatalf("expected text part functionResponse to remain null, got type=%v raw=%s; out=%s", nullField.Type, nullField.Raw, out)
		}
		if got := ojson.GetBytesNoCopy(out, "contents.1.parts.1.functionResponse.name").String(); got != "Read" {
			t.Fatalf("contents.1.parts.1.functionResponse.name = %q, want %q; out=%s", got, "Read", out)
		}
		if got := ojson.GetBytesNoCopy(out, "contents.1.parts.2.functionResponse.name").String(); got != "Grep" {
			t.Fatalf("contents.1.parts.2.functionResponse.name = %q, want %q; out=%s", got, "Grep", out)
		}
	})

	t.Run("null_and_non_object_functionResponse_with_named_responses_skips_backfill", func(t *testing.T) {
		input := []byte(`{
			"contents": [
				{
					"role": "model",
					"parts": [
						{"functionCall": {"name": "Read", "args": {}}}
					]
				},
				{
					"role": "user",
					"parts": [
						{"text": "note", "functionResponse": null},
						{"text": "note2", "function_response": "invalid"},
						{"functionResponse": {"name": "Read", "response": {"ok": true}}}
					]
				}
			]
		}`)

		needsBackfill, excess := geminiFunctionResponseNamesNeedBackfill(ojson.GetBytesNoCopy(input, "contents"))
		if needsBackfill || len(excess) != 0 {
			t.Fatalf("geminiFunctionResponseNamesNeedBackfill() = (%v, %v), want (false, [])", needsBackfill, excess)
		}

		out := backfillEmptyFunctionResponseNames(input)
		if &out[0] != &input[0] {
			t.Fatalf("expected input payload to be reused without mutation; out=%s", out)
		}
	})

	t.Run("null_camelCase_falls_back_to_snake_case_function_response", func(t *testing.T) {
		input := []byte(`{
			"contents": [
				{
					"role": "model",
					"parts": [
						{"functionCall": {"name": "Read", "args": {}}}
					]
				},
				{
					"role": "user",
					"parts": [
						{"functionResponse": null, "function_response": {"name": "", "response": {"ok": true}}}
					]
				}
			]
		}`)

		part := ojson.GetBytesNoCopy(input, "contents.1.parts.0")
		if key := geminiFunctionResponseFieldKey(part); key != "function_response" {
			t.Fatalf("geminiFunctionResponseFieldKey() = %q, want %q", key, "function_response")
		}

		out := backfillEmptyFunctionResponseNames(input)
		nullField := ojson.GetBytesNoCopy(out, "contents.1.parts.0.functionResponse")
		if nullField.Type != ojson.Null || nullField.Raw != "null" {
			t.Fatalf("expected null functionResponse to remain null, got type=%v raw=%s; out=%s", nullField.Type, nullField.Raw, out)
		}
		if got := ojson.GetBytesNoCopy(out, "contents.1.parts.0.function_response.name").String(); got != "Read" {
			t.Fatalf("contents.1.parts.0.function_response.name = %q, want %q; out=%s", got, "Read", out)
		}

		converted, errConv := ConvertGeminiRequestToGemini("gemini-test", input, false)
		if errConv != nil {
			t.Fatalf("ConvertGeminiRequestToGemini returned error: %v", errConv)
		}
		convNull := ojson.GetBytesNoCopy(converted, "contents.1.parts.0.functionResponse")
		if convNull.Type != ojson.Null || convNull.Raw != "null" {
			t.Fatalf("converted request mutated null functionResponse: type=%v raw=%s; out=%s", convNull.Type, convNull.Raw, converted)
		}
		if got := ojson.GetBytesNoCopy(converted, "contents.1.parts.0.function_response.name").String(); got != "Read" {
			t.Fatalf("converted function_response.name = %q, want %q; out=%s", got, "Read", converted)
		}
	})

	t.Run("legacy_non_array_parts_ignores_null_functionResponse", func(t *testing.T) {
		input := []byte(`{
			"contents": [
				{
					"role": "model",
					"parts": [
						{"functionCall": {"name": "Read", "args": {}}}
					]
				},
				{
					"role": "user",
					"parts": {
						"0": {"text": "note", "functionResponse": null},
						"1": {"functionResponse": {"name": "", "response": {"ok": true}}}
					}
				}
			]
		}`)

		out := backfillEmptyFunctionResponseNames(input)
		nullField := ojson.GetBytesNoCopy(out, "contents.1.parts.0.functionResponse")
		if nullField.Type != ojson.Null || nullField.Raw != "null" {
			t.Fatalf("expected legacy text part functionResponse to remain null, got type=%v raw=%s; out=%s", nullField.Type, nullField.Raw, out)
		}
		if got := ojson.GetBytesNoCopy(out, "contents.1.parts.1.functionResponse.name").String(); got != "Read" {
			t.Fatalf("legacy contents.1.parts.1.functionResponse.name = %q, want %q; out=%s", got, "Read", out)
		}
	})
}

func TestBackfillEmptyFunctionResponseNames_CaseInsensitiveModelRole(t *testing.T) {
	roles := []string{"MODEL", "Model", " model "}
	for _, role := range roles {
		t.Run("array_parts_"+strings.TrimSpace(role), func(t *testing.T) {
			input := []byte(`{
				"contents": [
					{
						"role": "` + role + `",
						"parts": [
							{"functionCall": {"name": "Bash", "args": {"cmd": "ls"}}}
						]
					},
					{
						"role": "user",
						"parts": [
							{"functionResponse": {"name": "", "response": {"output": "ok"}}}
						]
					}
				]
			}`)

			needsBackfill, excess := geminiFunctionResponseNamesNeedBackfill(ojson.GetBytesNoCopy(input, "contents"))
			if !needsBackfill || len(excess) != 0 {
				t.Fatalf("geminiFunctionResponseNamesNeedBackfill(role=%q) = (%v, %v), want (true, [])", role, needsBackfill, excess)
			}

			out := backfillEmptyFunctionResponseNames(input)
			if got := ojson.GetBytesNoCopy(out, "contents.1.parts.0.functionResponse.name").String(); got != "Bash" {
				t.Fatalf("contents.1.parts.0.functionResponse.name (role=%q) = %q, want %q; out=%s", role, got, "Bash", out)
			}
		})

		t.Run("legacy_non_array_parts_"+strings.TrimSpace(role), func(t *testing.T) {
			input := []byte(`{
				"contents": [
					{
						"role": "` + role + `",
						"parts": [
							{"functionCall": {"name": "Bash", "args": {"cmd": "ls"}}}
						]
					},
					{
						"role": "user",
						"parts": {
							"0": {"functionResponse": {"name": "", "response": {"output": "ok"}}}
						}
					}
				]
			}`)

			out := backfillEmptyFunctionResponseNames(input)
			if got := ojson.GetBytesNoCopy(out, "contents.1.parts.0.functionResponse.name").String(); got != "Bash" {
				t.Fatalf("legacy contents.1.parts.0.functionResponse.name (role=%q) = %q, want %q; out=%s", role, got, "Bash", out)
			}
		})

		t.Run("convert_entrypoint_"+strings.TrimSpace(role), func(t *testing.T) {
			input := []byte(`{
				"contents": [
					{
						"role": "` + role + `",
						"parts": [
							{"functionCall": {"name": "Bash", "args": {"cmd": "ls"}}}
						]
					},
					{
						"role": "USER",
						"parts": [
							{"functionResponse": {"name": "", "response": {"output": "ok"}}}
						]
					}
				]
			}`)

			out, errConv := ConvertGeminiRequestToGemini("gemini-test", input, false)
			if errConv != nil {
				t.Fatalf("ConvertGeminiRequestToGemini returned error: %v", errConv)
			}
			if gotRole := ojson.GetBytesNoCopy(out, "contents.0.role").String(); gotRole != "model" {
				t.Fatalf("contents.0.role (input=%q) = %q, want %q; out=%s", role, gotRole, "model", out)
			}
			if gotRole := ojson.GetBytesNoCopy(out, "contents.1.role").String(); gotRole != "user" {
				t.Fatalf("contents.1.role = %q, want %q; out=%s", gotRole, "user", out)
			}
			if got := ojson.GetBytesNoCopy(out, "contents.1.parts.0.functionResponse.name").String(); got != "Bash" {
				t.Fatalf("contents.1.parts.0.functionResponse.name (role=%q) = %q, want %q; out=%s", role, got, "Bash", out)
			}
		})

		t.Run("convert_entrypoint_non_array_contents_"+strings.TrimSpace(role), func(t *testing.T) {
			input := []byte(`{
				"contents": {
					"0": {
						"role": "` + role + `",
						"parts": [
							{"functionCall": {"name": "Bash", "args": {"cmd": "ls"}}}
						]
					},
					"1": {
						"role": "USER",
						"parts": [
							{"functionResponse": {"name": "", "response": {"output": "ok"}}}
						]
					}
				}
			}`)

			out, errConv := ConvertGeminiRequestToGemini("gemini-test", input, false)
			if errConv != nil {
				t.Fatalf("ConvertGeminiRequestToGemini returned error: %v", errConv)
			}
			if gotRole := ojson.GetBytesNoCopy(out, "contents.0.role").String(); gotRole != "model" {
				t.Fatalf("non-array contents.0.role (input=%q) = %q, want %q; out=%s", role, gotRole, "model", out)
			}
			if gotRole := ojson.GetBytesNoCopy(out, "contents.1.role").String(); gotRole != "user" {
				t.Fatalf("non-array contents.1.role = %q, want %q; out=%s", gotRole, "user", out)
			}
			if got := ojson.GetBytesNoCopy(out, "contents.1.parts.0.functionResponse.name").String(); got != "Bash" {
				t.Fatalf("non-array contents.1.parts.0.functionResponse.name (role=%q) = %q, want %q; out=%s", role, got, "Bash", out)
			}
		})
	}
}

func TestConvertGeminiRequestToGemini_PreservesFunctionDeclarationsCasing_Issue9293(t *testing.T) {
	t.Run("camelCase functionDeclarations with parameters stays camelCase and lowercases types", func(t *testing.T) {
		input := []byte(`{
			"contents": [{"role": "user", "parts": [{"text": "test tools"}]}],
			"tools": [
				{
					"functionDeclarations": [
						{
							"name": "send_message",
							"description": "Send a message.",
							"parameters": {
								"type": "OBJECT",
								"properties": {
									"Message": {
										"type": "STRING",
										"minLength": "1"
									}
								},
								"required": ["Message"]
							}
						}
					]
				}
			]
		}`)

		out, errConv := ConvertGeminiRequestToGemini("gemini-4-carbon", input, false)
		if errConv != nil {
			t.Fatalf("ConvertGeminiRequestToGemini returned error: %v", errConv)
		}

		if ojson.GetBytesNoCopy(out, "tools.0.function_declarations").Exists() {
			t.Fatalf("expected camelCase functionDeclarations to be preserved without renaming to function_declarations; out=%s", out)
		}
		decl := ojson.GetBytesNoCopy(out, "tools.0.functionDeclarations.0")
		if !decl.Exists() {
			t.Fatalf("expected tools.0.functionDeclarations.0 to exist; out=%s", out)
		}
		if decl.Get("parameters").Exists() {
			t.Fatalf("expected parameters to be rewritten to parametersJsonSchema; decl=%s", decl.Raw)
		}
		schema := decl.Get("parametersJsonSchema")
		if !schema.Exists() {
			t.Fatalf("expected parametersJsonSchema to exist; decl=%s", decl.Raw)
		}
		if got := schema.Get("type").String(); got != "object" {
			t.Errorf("parametersJsonSchema.type = %q, want %q; schema=%s", got, "object", schema.Raw)
		}
		if got := schema.Get("properties.Message.type").String(); got != "string" {
			t.Errorf("parametersJsonSchema.properties.Message.type = %q, want %q; schema=%s", got, "string", schema.Raw)
		}
		if got := schema.Get("properties.Message.minLength"); got.Type != ojson.Number || got.Int() != 1 {
			t.Errorf("parametersJsonSchema.properties.Message.minLength = %s (type %v), want number 1", got.Raw, got.Type)
		}
	})

	t.Run("camelCase functionDeclarations already normalized keeps key unchanged", func(t *testing.T) {
		input := []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"tools":[{"functionDeclarations":[{"name":"ping","parametersJsonSchema":{"type":"object","properties":{"q":{"type":"string"}}}}]}],"safetySettings":[]}`)
		out, errConv := ConvertGeminiRequestToGemini("gemini-4-carbon", input, false)
		if errConv != nil {
			t.Fatalf("ConvertGeminiRequestToGemini returned error: %v", errConv)
		}
		if ojson.GetBytesNoCopy(out, "tools.0.function_declarations").Exists() {
			t.Fatalf("unexpected function_declarations key created; out=%s", out)
		}
		if !ojson.GetBytesNoCopy(out, "tools.0.functionDeclarations.0.parametersJsonSchema").Exists() {
			t.Fatalf("expected tools.0.functionDeclarations.0.parametersJsonSchema to remain; out=%s", out)
		}
		if &out[0] != &input[0] {
			t.Fatalf("already-normalized camelCase functionDeclarations payload should reuse input buffer")
		}
	})

	t.Run("snake_case function_declarations stays snake_case and uses parameters_json_schema", func(t *testing.T) {
		input := []byte(`{
			"contents": [{"role": "user", "parts": [{"text": "test tools"}]}],
			"tools": [
				{
					"function_declarations": [
						{
							"name": "send_message",
							"parameters": {
								"type": "OBJECT",
								"properties": {
									"Message": {"type": "STRING", "minLength": "1"}
								}
							}
						},
						{
							"name": "already_json_schema",
							"parameters_json_schema": {
								"type": "OBJECT",
								"properties": {
									"Count": {"type": "INTEGER"}
								}
							}
						}
					]
				}
			]
		}`)

		out, errConv := ConvertGeminiRequestToGemini("gemini-4-carbon", input, false)
		if errConv != nil {
			t.Fatalf("ConvertGeminiRequestToGemini returned error: %v", errConv)
		}
		if ojson.GetBytesNoCopy(out, "tools.0.functionDeclarations").Exists() {
			t.Fatalf("expected snake_case function_declarations not to create functionDeclarations; out=%s", out)
		}
		decl0 := ojson.GetBytesNoCopy(out, "tools.0.function_declarations.0")
		if decl0.Get("parameters").Exists() || decl0.Get("parametersJsonSchema").Exists() {
			t.Fatalf("expected snake_case declaration to rewrite parameters to parameters_json_schema; decl=%s", decl0.Raw)
		}
		schema0 := decl0.Get("parameters_json_schema")
		if schema0.Get("type").String() != "object" || schema0.Get("properties.Message.type").String() != "string" || schema0.Get("properties.Message.minLength").Int() != 1 {
			t.Fatalf("unexpected snake_case parameters_json_schema: %s", schema0.Raw)
		}
		schema1 := ojson.GetBytesNoCopy(out, "tools.0.function_declarations.1.parameters_json_schema")
		if schema1.Get("type").String() != "object" || schema1.Get("properties.Count.type").String() != "integer" {
			t.Fatalf("unexpected existing parameters_json_schema normalization: %s", schema1.Raw)
		}
	})

	t.Run("camelCase functionDeclarations with existing uppercase parametersJsonSchema normalizes in place", func(t *testing.T) {
		input := []byte(`{
			"contents": [{"role": "user", "parts": [{"text": "hi"}]}],
			"tools": [
				{
					"functionDeclarations": [
						{
							"name": "lookup",
							"parametersJsonSchema": {
								"type": "OBJECT",
								"properties": {
									"Query": {"type": "STRING", "minLength": "2"}
								}
							}
						}
					],
					"googleSearch": {}
				}
			]
		}`)

		out, errConv := ConvertGeminiRequestToGemini("gemini-4-carbon", input, false)
		if errConv != nil {
			t.Fatalf("ConvertGeminiRequestToGemini returned error: %v", errConv)
		}
		if ojson.GetBytesNoCopy(out, "tools.0.function_declarations").Exists() {
			t.Fatalf("unexpected function_declarations key created; out=%s", out)
		}
		if !ojson.GetBytesNoCopy(out, "tools.0.googleSearch").Exists() {
			t.Fatalf("expected sibling googleSearch key to remain; out=%s", out)
		}
		schema := ojson.GetBytesNoCopy(out, "tools.0.functionDeclarations.0.parametersJsonSchema")
		if schema.Get("type").String() != "object" || schema.Get("properties.Query.type").String() != "string" || schema.Get("properties.Query.minLength").Int() != 2 {
			t.Fatalf("unexpected normalized parametersJsonSchema: %s", schema.Raw)
		}
	})

	t.Run("explicit null parameters preserves and normalizes existing json schema carrier", func(t *testing.T) {
		input := []byte(`{
			"contents": [{"role": "user", "parts": [{"text": "hi"}]}],
			"tools": [
				{
					"function_declarations": [
						{
							"name": "lookup_snake",
							"parameters": null,
							"parameters_json_schema": {
								"type": "OBJECT",
								"properties": {
									"city": {"type": "STRING"}
								}
							}
						},
						{
							"name": "lookup_snake_alt",
							"parameters": null,
							"parametersJsonSchema": {
								"type": "OBJECT",
								"properties": {
									"city": {"type": "STRING"}
								}
							}
						}
					]
				},
				{
					"functionDeclarations": [
						{
							"name": "lookup_camel",
							"parameters": null,
							"parametersJsonSchema": {
								"type": "OBJECT",
								"properties": {
									"city": {"type": "STRING"}
								}
							}
						}
					]
				}
			]
		}`)

		out, errConv := ConvertGeminiRequestToGemini("gemini-4-carbon", input, false)
		if errConv != nil {
			t.Fatalf("ConvertGeminiRequestToGemini returned error: %v", errConv)
		}

		declSnake := ojson.GetBytesNoCopy(out, "tools.0.function_declarations.0")
		if declSnake.Get("parameters").Exists() || declSnake.Get("parametersJsonSchema").Exists() {
			t.Fatalf("expected null parameters removed without conflicting alias: %s", declSnake.Raw)
		}
		schemaSnake := declSnake.Get("parameters_json_schema")
		if !schemaSnake.IsObject() || schemaSnake.Get("type").String() != "object" || schemaSnake.Get("properties.city.type").String() != "string" {
			t.Fatalf("expected valid snake_case parameters_json_schema preserved and normalized: %s", declSnake.Raw)
		}

		declSnakeAlt := ojson.GetBytesNoCopy(out, "tools.0.function_declarations.1")
		if declSnakeAlt.Get("parameters").Exists() || declSnakeAlt.Get("parameters_json_schema").Exists() {
			t.Fatalf("expected null parameters removed and alt schema preserved: %s", declSnakeAlt.Raw)
		}
		schemaSnakeAlt := declSnakeAlt.Get("parametersJsonSchema")
		if !schemaSnakeAlt.IsObject() || schemaSnakeAlt.Get("type").String() != "object" || schemaSnakeAlt.Get("properties.city.type").String() != "string" {
			t.Fatalf("expected valid alt parametersJsonSchema preserved and normalized: %s", declSnakeAlt.Raw)
		}

		declCamel := ojson.GetBytesNoCopy(out, "tools.1.functionDeclarations.0")
		if declCamel.Get("parameters").Exists() || declCamel.Get("parameters_json_schema").Exists() {
			t.Fatalf("expected null parameters removed without conflicting alias: %s", declCamel.Raw)
		}
		schemaCamel := declCamel.Get("parametersJsonSchema")
		if !schemaCamel.IsObject() || schemaCamel.Get("type").String() != "object" || schemaCamel.Get("properties.city.type").String() != "string" {
			t.Fatalf("expected valid camelCase parametersJsonSchema preserved and normalized: %s", declCamel.Raw)
		}
	})

	t.Run("non-null parameters deletes conflicting alternate json schema alias", func(t *testing.T) {
		input := []byte(`{
			"contents": [{"role": "user", "parts": [{"text": "hi"}]}],
			"tools": [
				{
					"function_declarations": [
						{
							"name": "snake_conflict",
							"parameters": {"type": "OBJECT", "properties": {"city": {"type": "STRING"}}},
							"parametersJsonSchema": {"type": "OBJECT", "properties": {"stale": {"type": "STRING"}}}
						}
					]
				},
				{
					"functionDeclarations": [
						{
							"name": "camel_conflict",
							"parameters": {"type": "OBJECT", "properties": {"city": {"type": "STRING"}}},
							"parameters_json_schema": {"type": "OBJECT", "properties": {"stale": {"type": "STRING"}}}
						}
					]
				}
			]
		}`)

		out, errConv := ConvertGeminiRequestToGemini("gemini-4-carbon", input, false)
		if errConv != nil {
			t.Fatalf("ConvertGeminiRequestToGemini returned error: %v", errConv)
		}

		declSnake := ojson.GetBytesNoCopy(out, "tools.0.function_declarations.0")
		if declSnake.Get("parameters").Exists() || declSnake.Get("parametersJsonSchema").Exists() {
			t.Fatalf("expected conflicting camelCase alias deleted on snake_case declaration: %s", declSnake.Raw)
		}
		if got := declSnake.Get("parameters_json_schema.properties.city.type").String(); got != "string" {
			t.Fatalf("expected normalized parameters_json_schema from parameters: %s", declSnake.Raw)
		}

		declCamel := ojson.GetBytesNoCopy(out, "tools.1.functionDeclarations.0")
		if declCamel.Get("parameters").Exists() || declCamel.Get("parameters_json_schema").Exists() {
			t.Fatalf("expected conflicting snake_case alias deleted on camelCase declaration: %s", declCamel.Raw)
		}
		if got := declCamel.Get("parametersJsonSchema.properties.city.type").String(); got != "string" {
			t.Fatalf("expected normalized parametersJsonSchema from parameters: %s", declCamel.Raw)
		}
	})
}

func TestConvertGeminiRequestToGemini_LowercasesProtobufSchemaTypes_Issue9293(t *testing.T) {
	input := []byte(`{
		"contents": [{"role": "user", "parts": [{"text": "hello"}]}],
		"tools": [{
			"functionDeclarations": [{
				"name": "all_types",
				"parameters": {
					"type": "OBJECT",
					"properties": {
						"str": {"type": "STRING", "enum": ["OBJECT", "STRING"], "default": "OBJECT", "example": "STRING", "examples": ["ARRAY", {"type": "OBJECT"}]},
						"num": {"type": "NUMBER"},
						"int": {"type": "INTEGER"},
						"bool": {"type": "BOOLEAN"},
						"arr": {"type": "ARRAY", "items": {"type": "STRING"}},
						"nil": {"type": "NULL"},
						"type": {"type": "STRING"}
					},
					"x-metadata": {"type": "OBJECT"}
				}
			}]
		}],
		"generationConfig": {
			"responseSchema": {
				"type": "OBJECT",
				"properties": {
					"score": {"type": "NUMBER"},
					"tags": {"type": "ARRAY", "items": {"type": "STRING"}}
				}
			}
		}
	}`)

	out, errConv := ConvertGeminiRequestToGemini("gemini-4-carbon", input, false)
	if errConv != nil {
		t.Fatalf("ConvertGeminiRequestToGemini returned error: %v", errConv)
	}

	params := ojson.GetBytesNoCopy(out, "tools.0.functionDeclarations.0.parametersJsonSchema")
	for _, tc := range []struct {
		path string
		want string
	}{
		{"type", "object"},
		{"properties.str.type", "string"},
		{"properties.num.type", "number"},
		{"properties.int.type", "integer"},
		{"properties.bool.type", "boolean"},
		{"properties.arr.type", "array"},
		{"properties.arr.items.type", "string"},
		{"properties.nil.type", "null"},
		{"properties.type.type", "string"},
		{"properties.str.enum.0", "OBJECT"},
		{"properties.str.enum.1", "STRING"},
		{"properties.str.default", "OBJECT"},
		{"properties.str.example", "STRING"},
		{"properties.str.examples.0", "ARRAY"},
		{"properties.str.examples.1.type", "OBJECT"},
		{"x-metadata.type", "OBJECT"},
	} {
		got := params.Get(tc.path)
		if got.Type != ojson.String || got.String() != tc.want {
			t.Errorf("parametersJsonSchema.%s = %s (type %v), want %q; schema=%s", tc.path, got.Raw, got.Type, tc.want, params.Raw)
		}
	}

	respSchema := ojson.GetBytesNoCopy(out, "generationConfig.responseJsonSchema")
	for _, tc := range []struct {
		path string
		want string
	}{
		{"type", "object"},
		{"properties.score.type", "number"},
		{"properties.tags.type", "array"},
		{"properties.tags.items.type", "string"},
	} {
		got := respSchema.Get(tc.path)
		if got.Type != ojson.String || got.String() != tc.want {
			t.Errorf("responseJsonSchema.%s = %s (type %v), want %q; schema=%s", tc.path, got.Raw, got.Type, tc.want, respSchema.Raw)
		}
	}
}
