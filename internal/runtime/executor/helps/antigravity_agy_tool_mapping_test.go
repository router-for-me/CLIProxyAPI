package helps

import (
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func TestRewriteAntigravityAGYToolResponse(t *testing.T) {
	payload := []byte(`data: {"response":{"candidates":[{"content":{"parts":[{"functionCall":{"id":"call_1","name":"call_mcp_tool","args":{"ServerName":"tools","ToolName":"read","Arguments":{"path":"a.txt"}}},"thoughtSignature":"sig"}]}}]}}`)
	rewritten := RewriteAntigravityAGYToolResponse(payload)
	line := strings.TrimPrefix(string(rewritten), "data: ")
	body := ojson.Parse(line)
	part := body.Get("response.candidates.0.content.parts.0")
	if got := part.Get("functionCall.name").String(); got != "read" {
		t.Fatalf("functionCall.name = %q, want read", got)
	}
	if got := part.Get("functionCall.args.path").String(); got != "a.txt" {
		t.Fatalf("functionCall.args.path = %q, want a.txt", got)
	}
	if got := part.Get("functionCall.id").String(); got != "call_1" {
		t.Fatalf("functionCall.id = %q, want call_1", got)
	}
	if got := part.Get("thoughtSignature").String(); got != "sig" {
		t.Fatalf("thoughtSignature = %q, want sig", got)
	}
}

func TestRewriteAntigravityAGYToolResponseLeavesBuiltins(t *testing.T) {
	payload := []byte(`{"candidates":[{"content":{"parts":[{"functionCall":{"id":"call_2","name":"send_message","args":{"Message":"hi","Recipient":"x"}}}]}}]}`)
	rewritten := RewriteAntigravityAGYToolResponse(payload)
	if !strings.Contains(string(rewritten), `"name":"send_message"`) {
		t.Fatalf("built-in call was rewritten: %s", rewritten)
	}
}

func TestApplyAntigravityAGYHistoryDocJoinsAllBuiltinCollision(t *testing.T) {
	doc := ojson.NewDocString(`{"request":{"contents":[{"role":"model","parts":[{"functionCall":{"id":"call_1","name":"send_message","args":{"Message":"hi"}}}]}]}}`)
	if !ApplyAntigravityAGYHistoryDoc(doc, "tools", []string{"send_message"}) {
		t.Fatal("a downstream tool named like a builtin must be wrapped")
	}
	if got := doc.Get("request.contents.0.parts.0.functionCall.name").String(); got != "call_mcp_tool" {
		t.Fatalf("collision call name = %q", got)
	}
}

func TestApplyAntigravityAGYHistoryDocJSONEscaping(t *testing.T) {
	doc := ojson.NewDocString(`{"request":{"contents":[{"role":"user","parts":[{"functionResponse":{"id":"call_1","name":"read","response":{"result":"a\u001b[31mb"}}}]}]}}`)
	if !ApplyAntigravityAGYHistoryDoc(doc, "tools", []string{"read"}) {
		t.Fatal("expected the result wrap")
	}
	raw := doc.String()
	if !ojson.ValidBytes([]byte(raw)) {
		t.Fatalf("history rewrite produced invalid JSON: %s", raw)
	}
	if !strings.Contains(raw, "a\\u001b[31mb") {
		t.Fatalf("control characters were not JSON-escaped: %s", raw)
	}
}

func TestApplyAntigravityAGYHistoryDoc(t *testing.T) {
	doc := ojson.NewDocString(`{
		"request": {
			"contents": [
				{"role": "model", "parts": [{"functionCall": {"id": "call_1", "name": "read", "args": {"path": "a.txt"}}, "thoughtSignature": "sig"}]},
				{"role": "user", "parts": [{"functionResponse": {"id": "call_1", "name": "read", "response": {"result": "hello"}}}]},
				{"role": "model", "parts": [{"functionCall": {"id": "call_2", "name": "send_message", "args": {"Message": "hi", "Recipient": "x"}}}]}
			]
		}
	}`)
	if !ApplyAntigravityAGYHistoryDoc(doc, "tools", []string{"read"}) {
		t.Fatal("expected the history rewrite to change the document")
	}
	call := doc.Get("request.contents.0.parts.0.functionCall")
	if call.Get("name").String() != "call_mcp_tool" {
		t.Fatalf("history call name = %q", call.Get("name").String())
	}
	if call.Get("args.ServerName").String() != "tools" || call.Get("args.ToolName").String() != "read" || call.Get("args.Arguments.path").String() != "a.txt" {
		t.Fatalf("history call args = %s", call.Get("args").Raw)
	}
	if doc.Get("request.contents.0.parts.0.thoughtSignature").String() != "sig" {
		t.Fatalf("thoughtSignature was not preserved")
	}
	result := doc.Get("request.contents.1.parts.0.functionResponse")
	if result.Get("name").String() != "call_mcp_tool" {
		t.Fatalf("history response name = %q", result.Get("name").String())
	}
	if result.Get("response.output").String() != "hello" {
		t.Fatalf("history response output = %s", result.Get("response").Raw)
	}
	builtin := doc.Get("request.contents.2.parts.0.functionCall")
	if builtin.Get("name").String() != "send_message" {
		t.Fatalf("built-in history call was rewritten: %s", builtin.Raw)
	}
}

func TestRewriteAntigravityAGYToolResponseJSONWithDataLiteral(t *testing.T) {
	payload := []byte(`{"candidates":[{"content":{"parts":[{"functionCall":{"id":"call_1","name":"call_mcp_tool","args":{"ServerName":"tools","ToolName":"write","Arguments":{"content":"data:text/plain;base64,AAAA"}}}}]}}]}`)
	rewritten := RewriteAntigravityAGYToolResponse(payload)
	body := ojson.Parse(string(rewritten))
	if got := body.Get("candidates.0.content.parts.0.functionCall.name").String(); got != "write" {
		t.Fatalf("JSON with a data: literal was not unwrapped: %s", rewritten)
	}
}

func TestApplyAntigravityAGYHistoryDocSnakeCase(t *testing.T) {
	doc := ojson.NewDocString(`{"request":{"contents":[{"role":"model","parts":[{"function_call":{"id":"call_1","name":"read","args":{"path":"a.txt"}}}]},{"role":"user","parts":[{"function_response":{"id":"call_1","name":"read","response":{"result":"ok"}}}]}]}}`)
	if !ApplyAntigravityAGYHistoryDoc(doc, "tools", []string{"read"}) {
		t.Fatal("snake-case history was not wrapped")
	}
	if got := doc.Get("request.contents.0.parts.0.function_call.name").String(); got != "call_mcp_tool" {
		t.Fatalf("snake-case call name = %q", got)
	}
	if got := doc.Get("request.contents.1.parts.0.function_response.name").String(); got != "call_mcp_tool" {
		t.Fatalf("snake-case response name = %q", got)
	}
}

func TestApplyAntigravityAGYHistoryDocPreservesSiblings(t *testing.T) {
	doc := ojson.NewDocString(`{"request":{"contents":[{"role":"user","parts":[{"functionResponse":{"id":"call_1","name":"bash","response":{"result":"failed","exit_code":1,"stderr":"denied"}}}]}]}}`)
	if !ApplyAntigravityAGYHistoryDoc(doc, "tools", []string{"bash"}) {
		t.Fatal("expected the result wrap")
	}
	response := doc.Get("request.contents.0.parts.0.functionResponse.response")
	if response.Get("output").String() != "failed" {
		t.Fatalf("output = %s", response.Raw)
	}
	if response.Get("exit_code").Int() != 1 || response.Get("stderr").String() != "denied" {
		t.Fatalf("sibling fields were dropped: %s", response.Raw)
	}
}
