package util

import (
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func TestEncodeJSONSchemaAsGeminiProtoJSONMatchesAGYFunctionParameters(t *testing.T) {
	// Captured from AGY custom_agent streamGenerateContent (gemini-4-neon-high):
	// send_message, call_mcp_tool, manage_task. Input is the JSON Schema CPA
	// receives from clients; output must match AGY's protojson Schema dialect.
	cases := []struct {
		name  string
		input string
		want  string
	}{
		{
			name: "send_message",
			input: `{
  "type": "object",
  "properties": {
    "Message": {
      "type": "string",
      "description": "Content of the message.",
      "minLength": 1
    },
    "Recipient": {
      "type": "string",
      "description": "Conversation ID of the agent to message.",
      "minLength": 1
    }
  },
  "required": [
    "Recipient",
    "Message"
  ]
}`,
			want: `{
  "type": "OBJECT",
  "properties": {
    "Message": {
      "type": "STRING",
      "description": "Content of the message.",
      "minLength": "1"
    },
    "Recipient": {
      "type": "STRING",
      "description": "Conversation ID of the agent to message.",
      "minLength": "1"
    }
  },
  "required": [
    "Recipient",
    "Message"
  ]
}`,
		},
		{
			name: "call_mcp_tool",
			input: `{
  "type": "object",
  "properties": {
    "Arguments": {
      "description": "Arguments to pass to the tool."
    },
    "ServerName": {
      "type": "STRING",
      "description": "Name of the MCP server."
    },
    "ToolName": {
      "type": "string",
      "description": "Name of the tool to call."
    }
  },
  "required": [
    "ServerName",
    "ToolName",
    "Arguments"
  ]
}`,
			want: `{
  "type": "OBJECT",
  "properties": {
    "Arguments": {
      "description": "Arguments to pass to the tool."
    },
    "ServerName": {
      "type": "STRING",
      "description": "Name of the MCP server."
    },
    "ToolName": {
      "type": "STRING",
      "description": "Name of the tool to call."
    }
  },
  "required": [
    "ServerName",
    "ToolName",
    "Arguments"
  ]
}`,
		},
		{
			name: "manage_task_keeps_enum",
			input: `{
  "type": "object",
  "properties": {
    "Action": {
      "type": "string",
      "description": "'list' reports the running tasks; the other actions operate on the task named in TaskId.",
      "enum": ["list", "kill", "status", "send_input"]
    },
    "Input": {
      "type": "string",
      "description": "Input to deliver to the task. Required for 'send_input'."
    },
    "TaskId": {
      "type": "string",
      "description": "Task to manage, as reported by 'list'. Required for 'kill', 'status' and 'send_input'."
    }
  },
  "required": ["Action"]
}`,
			want: `{
  "type": "OBJECT",
  "properties": {
    "Action": {
      "type": "STRING",
      "description": "'list' reports the running tasks; the other actions operate on the task named in TaskId.",
      "enum": ["list", "kill", "status", "send_input"]
    },
    "Input": {
      "type": "STRING",
      "description": "Input to deliver to the task. Required for 'send_input'."
    },
    "TaskId": {
      "type": "STRING",
      "description": "Task to manage, as reported by 'list'. Required for 'kill', 'status' and 'send_input'."
    }
  },
  "required": ["Action"]
}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := EncodeJSONSchemaAsGeminiProtoJSON(tc.input)
			compareJSON(t, tc.want, got)
			if recoded := EncodeJSONSchemaAsGeminiProtoJSON(got); recoded != got {
				t.Fatalf("encode is not idempotent:\nfirst:  %s\nsecond: %s", got, recoded)
			}
		})
	}
}

func TestEncodeJSONSchemaAsGeminiProtoJSONKeepsClientPropertyNames(t *testing.T) {
	input := `{"type":"object","properties":{"command":{"type":"string"},"timeout":{"type":"number"}},"required":["command"]}`
	got := ojson.Parse(EncodeJSONSchemaAsGeminiProtoJSON(input))
	if got.Get("type").String() != "OBJECT" {
		t.Fatalf("type = %q, want OBJECT", got.Get("type").String())
	}
	if !got.Get("properties.command").Exists() || got.Get("properties.Command").Exists() {
		t.Fatalf("property names should stay as sent: %s", got.Raw)
	}
	if got.Get("properties.command.type").String() != "STRING" || got.Get("properties.timeout.type").String() != "NUMBER" {
		t.Fatalf("nested types not encoded: %s", got.Raw)
	}
}

func TestEncodeJSONSchemaAsGeminiProtoJSONNumericProtoTypes(t *testing.T) {
	input := `{"type":6,"properties":{"query":{"type":1},"tags":{"type":5,"items":{"type":1},"minItems":1}}}`
	got := EncodeJSONSchemaAsGeminiProtoJSON(input)
	parsed := ojson.Parse(got)
	for path, want := range map[string]string{
		"type":                       "OBJECT",
		"properties.query.type":      "STRING",
		"properties.tags.type":       "ARRAY",
		"properties.tags.items.type": "STRING",
		"properties.tags.minItems":   "1",
	} {
		val := parsed.Get(path)
		if val.Type == ojson.String {
			if val.String() != want {
				t.Errorf("%s = %q, want %q (%s)", path, val.String(), want, got)
			}
			continue
		}
		t.Errorf("%s = %s, want string %q (%s)", path, val.Raw, want, got)
	}
}

func TestEncodeJSONSchemaAsGeminiProtoJSONThroughSchemaWrapper(t *testing.T) {
	wrapped := `{"schema":{"type":"object","properties":{"q":{"type":"string","minLength":1}}}}`
	got := ojson.Parse(EncodeJSONSchemaAsGeminiProtoJSON(wrapped)).Get("schema")
	if got.Get("type").String() != "OBJECT" || got.Get("properties.q.type").String() != "STRING" {
		t.Fatalf("wrapper inner schema was not encoded: %s", got.Raw)
	}
	if got.Get("properties.q.minLength").String() != "1" {
		t.Fatalf("wrapper minLength was not string-encoded: %s", got.Raw)
	}
}

func TestCleanJSONSchemaForAntigravityGeminiProtoToolKeepsAGYConstraints(t *testing.T) {
	input := `{"type":"object","title":"drop","$comment":"drop","properties":{"Action":{"type":"string","enum":["list","kill"],"minLength":1},"n":{"type":"number","enum":[1,2]},"range":{"type":"number","minimum":0,"maximum":10}},"required":["Action"]}`
	got := ojson.Parse(CleanJSONSchemaForAntigravityGeminiProtoTool(input, false))
	if got.Get("title").Exists() || got.Get("$comment").Exists() {
		t.Fatalf("unsupported metadata survived: %s", got.Raw)
	}
	if got.Get("type").String() != "OBJECT" {
		t.Fatalf("type = %q, want OBJECT: %s", got.Get("type").String(), got.Raw)
	}
	action := got.Get("properties.Action")
	if action.Get("type").String() != "STRING" || action.Get("minLength").String() != "1" {
		t.Fatalf("Action proto fields: %s", action.Raw)
	}
	enums := action.Get("enum").Array()
	if len(enums) != 2 || enums[0].String() != "list" || enums[1].String() != "kill" {
		t.Fatalf("string enum was dropped: %s", action.Raw)
	}
	n := got.Get("properties.n")
	if n.Get("type").String() != "NUMBER" {
		t.Fatalf("numeric enum type rewritten: %s", n.Raw)
	}
	if len(n.Get("enum").Array()) != 2 {
		t.Fatalf("numeric enum members dropped: %s", n.Raw)
	}
	for _, member := range n.Get("enum").Array() {
		if member.Type != ojson.String {
			t.Fatalf("enum member is not a string: %s", n.Raw)
		}
	}
	rangeSchema := got.Get("properties.range")
	if rangeSchema.Get("minimum").Type != ojson.Number || rangeSchema.Get("minimum").Raw != "0" ||
		rangeSchema.Get("maximum").Type != ojson.Number || rangeSchema.Get("maximum").Raw != "10" {
		t.Fatalf("Schema proto minimum/maximum must stay numeric: %s", rangeSchema.Raw)
	}
	if recleaned := CleanJSONSchemaForAntigravityGeminiProtoTool(got.Raw, false); recleaned != got.Raw {
		t.Fatalf("gemini proto tool cleaner is not idempotent:\nfirst:  %s\nsecond: %s", got.Raw, recleaned)
	}
}
