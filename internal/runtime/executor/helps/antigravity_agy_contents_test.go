package helps

import (
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func TestApplyAntigravityAGYContentsDoc(t *testing.T) {
	doc := ojson.NewDocString(`{"request":{"contents":[
		{"role":"user","parts":[{"text":"hello"}]},
		{"role":"model","parts":[{"functionCall":{"id":"call_1","name":"call_mcp_tool","args":{"ServerName":"tools","ToolName":"read","Arguments":{"path":"a"}}}}]},
		{"role":"user","parts":[{"functionResponse":{"id":"call_1","name":"call_mcp_tool","response":{"output":"ok"}}},{"text":"next"}]}
	]}}`)
	if !ApplyAntigravityAGYContentsDoc(doc) {
		t.Fatal("expected the contents transform to change the document")
	}
	contents := doc.Get("request.contents")
	if len(contents.Array()) != 4 {
		t.Fatalf("contents length = %d, want 4: %s", len(contents.Array()), doc.String())
	}
	first := contents.Get("0")
	if first.Get("role").String() != "user" || !strings.HasPrefix(first.Get("parts.0.text").String(), "<USER_REQUEST>\n") {
		t.Fatalf("user text was not wrapped: %s", first.Raw)
	}
	if got := contents.Get("2.role").String(); got != "model" {
		t.Fatalf("tool result role = %q, want model", got)
	}
	if !contents.Get("2.parts.0.functionResponse").Exists() {
		t.Fatalf("tool result content lost its functionResponse: %s", contents.Get("2").Raw)
	}
	userTail := contents.Get("3")
	if userTail.Get("role").String() != "user" || !strings.HasPrefix(userTail.Get("parts.0.text").String(), "<USER_REQUEST>\n") {
		t.Fatalf("tail user text was not split/wrapped: %s", userTail.Raw)
	}
	if ApplyAntigravityAGYContentsDoc(doc) {
		t.Fatal("contents transform should be idempotent")
	}
}

func TestApplyAntigravityAGYContentsDocKeepsImages(t *testing.T) {
	doc := ojson.NewDocString(`{"request":{"contents":[{"role":"user","parts":[{"text":"look"},{"inlineData":{"mimeType":"image/png","data":"AAAA"}}]}]}}`)
	if !ApplyAntigravityAGYContentsDoc(doc) {
		t.Fatal("expected the contents transform to change the document")
	}
	parts := doc.Get("request.contents.0.parts")
	if len(parts.Array()) != 2 || !parts.Get("1.inlineData").Exists() {
		t.Fatalf("image part was dropped: %s", parts.Raw)
	}
}
