package common

import (
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func TestInteractionsToolChoiceParseAndEmit(t *testing.T) {
	t.Run("official strings and allowed_tools round-trip cleanly", func(t *testing.T) {
		for _, tc := range []struct {
			input    string
			wantChat string
			wantResp string
		}{
			{
				input:    `"auto"`,
				wantChat: `"auto"`,
				wantResp: `"auto"`,
			},
			{
				input:    `"any"`,
				wantChat: `"required"`,
				wantResp: `"required"`,
			},
			{
				input:    `"none"`,
				wantChat: `"none"`,
				wantResp: `"none"`,
			},
			{
				input:    `"validated"`,
				wantChat: `"auto"`,
				wantResp: `"auto"`,
			},
			{
				input:    `{"allowed_tools":{"mode":"any","tools":["lookup"]}}`,
				wantChat: `{"type":"function","function":{"name":"lookup"}}`,
				wantResp: `{"type":"function","name":"lookup"}`,
			},
			{
				input:    `{"allowed_tools":{"mode":"auto","tools":["lookup"]}}`,
				wantChat: `{"type":"allowed_tools","allowed_tools":{"mode":"auto","tools":[{"type":"function","function":{"name":"lookup"}}]}}`,
				wantResp: `{"type":"allowed_tools","mode":"auto","tools":[{"type":"function","name":"lookup"}]}`,
			},
			{
				input:    `{"allowed_tools":{"mode":"any","tools":["a","b"]}}`,
				wantChat: `{"type":"allowed_tools","allowed_tools":{"mode":"required","tools":[{"type":"function","function":{"name":"a"}},{"type":"function","function":{"name":"b"}}]}}`,
				wantResp: `{"type":"allowed_tools","mode":"required","tools":[{"type":"function","name":"a"},{"type":"function","name":"b"}]}`,
			},
			{
				input:    `{"allowed_tools":{"mode":"validated","tools":["a","b"]}}`,
				wantChat: `{"type":"allowed_tools","allowed_tools":{"mode":"auto","tools":[{"type":"function","function":{"name":"a"}},{"type":"function","function":{"name":"b"}}]}}`,
				wantResp: `{"type":"allowed_tools","mode":"auto","tools":[{"type":"function","name":"a"},{"type":"function","name":"b"}]}`,
			},
			{
				input:    `{"allowed_tools":{"mode":"auto","tools":[]}}`,
				wantChat: `"none"`,
				wantResp: `"none"`,
			},
		} {
			parsed, ok := ParseInteractionsToolChoice(ojson.Parse(tc.input))
			if !ok {
				t.Fatalf("ParseInteractionsToolChoice(%s) returned !ok", tc.input)
			}
			chatDoc := ojson.NewDocString(`{}`)
			SetOpenAIChatToolChoiceDoc(chatDoc, parsed)
			if got := chatDoc.Get("tool_choice").Raw; got != tc.wantChat {
				t.Fatalf("Chat(%s) = %s, want %s", tc.input, got, tc.wantChat)
			}
			respDoc := ojson.NewDocString(`{}`)
			SetOpenAIResponsesToolChoiceDoc(respDoc, parsed)
			if got := respDoc.Get("tool_choice").Raw; got != tc.wantResp {
				t.Fatalf("Responses(%s) = %s, want %s", tc.input, got, tc.wantResp)
			}
		}
	})

	t.Run("SetInteractionsToolChoiceDoc emits only official ToolChoiceConfig", func(t *testing.T) {
		doc := ojson.NewDocString(`{}`)
		if !SetInteractionsToolChoiceDoc(doc, "generation_config.tool_choice", InteractionsToolChoice{
			Mode:         "any",
			AllowedTools: []string{"fn_a", "fn_b"},
			HasWhitelist: true,
		}) {
			t.Fatal("expected SetInteractionsToolChoiceDoc to succeed")
		}
		want := `{"allowed_tools":{"mode":"any","tools":["fn_a","fn_b"]}}`
		if got := doc.Get("generation_config.tool_choice").Raw; got != want {
			t.Fatalf("got %s, want %s", got, want)
		}
	})

	t.Run("unknown modes are ignored", func(t *testing.T) {
		if _, ok := ParseInteractionsToolChoice(ojson.Parse(`"bogus"`)); ok {
			t.Fatal("expected bogus mode string to fail")
		}
		if _, ok := ParseInteractionsToolChoice(ojson.Parse(`{"allowed_tools":{"mode":"bogus","tools":["a"]}}`)); ok {
			t.Fatal("expected bogus allowed_tools mode to fail")
		}
	})
}
