package helps

import (
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

const codeBuddyToolImagePayload = `{"messages":[
	{"role":"assistant","content":"","tool_calls":[{"id":"call_1","type":"function","function":{"name":"Read","arguments":"{}"}}]},
	{"role":"tool","tool_call_id":"call_1","content":[
		{"type":"text","text":"Image file read."},
		{"type":"image_url","image_url":{"url":"data:image/png;base64,AA=="}}
	]},
	{"role":"user","content":"what does it say?"}
]}`

func TestCodeBuddyModelExcludesImages(t *testing.T) {
	tests := []struct {
		name  string
		model string
		want  bool
	}{
		{name: "vision model keeps images", model: "deepseek-v4.1-flash", want: false},
		{name: "second vision model keeps images", model: "glm-5.4", want: false},
		{name: "unknown model keeps images", model: "not-a-catalog-model", want: false},
		{name: "empty model keeps images", model: "", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := CodeBuddyModelExcludesImages(tt.model); got != tt.want {
				t.Fatalf("CodeBuddyModelExcludesImages(%q) = %v, want %v", tt.model, got, tt.want)
			}
		})
	}
}

func TestNormalizeCodeBuddyToolResultsKeepsVisionImages(t *testing.T) {
	got := NormalizeCodeBuddyToolResults([]byte(codeBuddyToolImagePayload), "deepseek-v4.1-flash")
	if !strings.Contains(string(got), "image_url") {
		t.Fatalf("vision-capable model lost its tool result image: %s", string(got))
	}
	content := ojson.GetBytes(got, "messages.1.content")
	if !content.IsArray() {
		t.Fatalf("tool content is no longer an array: %s", string(got))
	}
	if len(content.Array()) != 2 {
		t.Fatalf("expected text and image parts to survive, got %d parts: %s", len(content.Array()), string(got))
	}
}

func TestNormalizeCodeBuddyToolResultsFlattensTextOnlyModel(t *testing.T) {
	// hunyuan-chat is catalogued with a text-only input modality, so its tool
	// result images must still be flattened.
	if !CodeBuddyModelExcludesImages("hunyuan-chat") {
		t.Skip("catalog no longer declares hunyuan-chat as text-only")
	}
	got := NormalizeCodeBuddyToolResults([]byte(codeBuddyToolImagePayload), "hunyuan-chat")
	if strings.Contains(string(got), "image_url") {
		t.Fatalf("text-only model kept its tool result image: %s", string(got))
	}
	if content := ojson.GetBytes(got, "messages.1.content").String(); !strings.Contains(content, openAIToolResultImageOmittedText) {
		t.Fatalf("expected omitted marker in tool content, got %q", content)
	}
}
