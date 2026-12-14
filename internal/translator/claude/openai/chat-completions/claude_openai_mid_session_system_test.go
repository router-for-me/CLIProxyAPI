package chat_completions

import (
	"context"
	"testing"

	"github.com/MoeForge/moego/ojson"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestConvertOpenAIRequestToClaude_MidSessionSystemStaysInPlace(t *testing.T) {
	inputJSON := []byte(`{"messages":[
		{"role":"system","content":"base"},
		{"role":"user","content":"q1"},
		{"role":"system","content":"reminder 1"},
		{"role":"assistant","content":"a1"},
		{"role":"user","content":"q2"},
		{"role":"developer","content":"reminder 2"}
	]}`)
	out, err := ConvertOpenAIRequestToClaude("claude-opus-5-5", inputJSON, false)
	if err != nil {
		t.Fatalf("ConvertOpenAIRequestToClaude() error = %v", err)
	}

	system := ojson.GetBytesNoCopy(out, "system").Array()
	if len(system) != 1 || system[0].Get("text").String() != "base" {
		t.Fatalf("system = %s, want only base", ojson.GetBytesNoCopy(out, "system").Raw)
	}
	wantRoles := []string{"user", "system", "assistant", "user", "system"}
	messages := ojson.GetBytesNoCopy(out, "messages").Array()
	if len(messages) != len(wantRoles) {
		t.Fatalf("message count = %d, want %d. Output: %s", len(messages), len(wantRoles), string(out))
	}
	for i, want := range wantRoles {
		if got := messages[i].Get("role").String(); got != want {
			t.Fatalf("messages[%d].role = %q, want %q", i, got, want)
		}
	}
	if got := messages[1].Get("content.0.text").String(); got != "reminder 1" {
		t.Fatalf("messages[1] text = %q, want reminder 1", got)
	}
	if got := messages[4].Get("content.0.text").String(); got != "reminder 2" {
		t.Fatalf("messages[4] text = %q, want reminder 2", got)
	}
}

func TestConvertOpenAIRequestToClaude_ConsecutiveMidSessionSystemsKeepSeparateTurns(t *testing.T) {
	inputJSON := []byte(`{"messages":[
		{"role":"system","content":"base"},
		{"role":"user","content":"q1"},
		{"role":"system","content":"s1"},
		{"role":"developer","content":"s2"}
	]}`)
	out, err := ConvertOpenAIRequestToClaude("claude-opus-5-5", inputJSON, false)
	if err != nil {
		t.Fatalf("ConvertOpenAIRequestToClaude() error = %v", err)
	}
	if got := ojson.GetBytesNoCopy(out, "messages.#.role").Raw; got != `["user","system","system"]` {
		t.Fatalf("messages roles = %s, want [user,system,system]; output=%s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "messages.1.content.0.text").String(); got != "s1" {
		t.Fatalf("messages.1 text = %q, want s1", got)
	}
	if got := ojson.GetBytesNoCopy(out, "messages.2.content.0.text").String(); got != "s2" {
		t.Fatalf("messages.2 text = %q, want s2", got)
	}
}

func TestConvertOpenAIRequestToClaude_AppendOnlyHistoryKeepsTranslatedPrefix(t *testing.T) {
	turn1 := []byte(`{"messages":[
		{"role":"system","content":"base"},
		{"role":"user","content":"q1"},
		{"role":"system","content":"budget 100"}
	]}`)
	turn2 := []byte(`{"messages":[
		{"role":"system","content":"base"},
		{"role":"user","content":"q1"},
		{"role":"system","content":"budget 100"},
		{"role":"assistant","content":"a1"},
		{"role":"user","content":"q2"},
		{"role":"system","content":"budget 90"}
	]}`)
	out1, err := ConvertOpenAIRequestToClaude("claude-opus-5-5", turn1, false)
	if err != nil {
		t.Fatalf("turn1 error = %v", err)
	}
	out2, err := ConvertOpenAIRequestToClaude("claude-opus-5-5", turn2, false)
	if err != nil {
		t.Fatalf("turn2 error = %v", err)
	}

	if a, b := ojson.GetBytesNoCopy(out1, "system").Raw, ojson.GetBytesNoCopy(out2, "system").Raw; a != b {
		t.Fatalf("system changed between turns: %s -> %s", a, b)
	}
	m1 := ojson.GetBytesNoCopy(out1, "messages").Array()
	m2 := ojson.GetBytesNoCopy(out2, "messages").Array()
	if len(m2) <= len(m1) {
		t.Fatalf("turn 2 should append messages: len(m1)=%d len(m2)=%d", len(m1), len(m2))
	}
	for i := range m1 {
		if m1[i].Raw != m2[i].Raw {
			t.Fatalf("messages[%d] changed between turns: %s -> %s", i, m1[i].Raw, m2[i].Raw)
		}
	}
}

func TestConvertOpenAIRequestToClaude_MidSessionSystemAfterAssistantWaitsForNextUserOrToolResult(t *testing.T) {
	t.Run("before next user", func(t *testing.T) {
		inputJSON := []byte(`{"messages":[
			{"role":"system","content":"base"},
			{"role":"user","content":"q1"},
			{"role":"assistant","content":"a1"},
			{"role":"developer","content":"mid"},
			{"role":"user","content":"q2"}
		]}`)
		out, err := ConvertOpenAIRequestToClaude("claude-opus-5-5", inputJSON, false)
		if err != nil {
			t.Fatalf("ConvertOpenAIRequestToClaude() error = %v", err)
		}
		if got := ojson.GetBytesNoCopy(out, "messages.#.role").Raw; got != `["user","assistant","user","system"]` {
			t.Fatalf("messages roles = %s, want [user,assistant,user,system]; output=%s", got, string(out))
		}
		if got := ojson.GetBytesNoCopy(out, "messages.3.content.0.text").String(); got != "mid" {
			t.Fatalf("messages.3 text = %q, want mid", got)
		}
	})

	t.Run("between tool call and tool result", func(t *testing.T) {
		inputJSON := []byte(`{"messages":[
			{"role":"user","content":"q1"},
			{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"read","arguments":"{}"}}]},
			{"role":"system","content":"mid tool rule"},
			{"role":"tool","tool_call_id":"call_1","content":"ok"}
		]}`)
		out, err := ConvertOpenAIRequestToClaude("claude-opus-5-5", inputJSON, false)
		if err != nil {
			t.Fatalf("ConvertOpenAIRequestToClaude() error = %v", err)
		}
		if got := ojson.GetBytesNoCopy(out, "messages.#.role").Raw; got != `["user","assistant","user","system"]` {
			t.Fatalf("messages roles = %s, want [user,assistant,user,system]; output=%s", got, string(out))
		}
		if got := ojson.GetBytesNoCopy(out, "messages.2.content.0.type").String(); got != "tool_result" {
			t.Fatalf("messages.2.content.0.type = %q, want tool_result", got)
		}
		if got := ojson.GetBytesNoCopy(out, "messages.3.content.0.text").String(); got != "mid tool rule" {
			t.Fatalf("messages.3 text = %q, want mid tool rule", got)
		}
	})
}

func TestConvertOpenAIRequestToClaude_MidSessionSystemWithoutFollowingUserStaysTopLevel(t *testing.T) {
	inputJSON := []byte(`{"messages":[
		{"role":"system","content":"base"},
		{"role":"user","content":"q1"},
		{"role":"assistant","content":"a1"},
		{"role":"system","content":"late"}
	],"response_format":{"type":"json_object"}}`)
	out, err := ConvertOpenAIRequestToClaude("claude-opus-5-5", inputJSON, false)
	if err != nil {
		t.Fatalf("ConvertOpenAIRequestToClaude() error = %v", err)
	}
	system := ojson.GetBytesNoCopy(out, "system").Array()
	if len(system) != 3 {
		t.Fatalf("system len = %d, want 3 (base, late, json instruction). Output: %s", len(system), string(out))
	}
	if got := system[0].Get("text").String(); got != "base" {
		t.Fatalf("system.0.text = %q, want base", got)
	}
	if got := system[1].Get("text").String(); got != "late" {
		t.Fatalf("system.1.text = %q, want late", got)
	}
	for _, m := range ojson.GetBytesNoCopy(out, "messages").Array() {
		if m.Get("role").String() == "system" {
			t.Fatalf("unexpected role=system turn after assistant. Output: %s", string(out))
		}
	}
}

func TestConvertOpenAIRequestToClaude_LegacyModelHoistsMidSessionSystem(t *testing.T) {
	inputJSON := []byte(`{"messages":[
		{"role":"user","content":"q1"},
		{"role":"system","content":"reminder"}
	]}`)
	out, err := ConvertOpenAIRequestToClaude("claude-opus-4-5", inputJSON, false)
	if err != nil {
		t.Fatalf("ConvertOpenAIRequestToClaude() error = %v", err)
	}
	if got := ojson.GetBytesNoCopy(out, "system.0.text").String(); got != "reminder" {
		t.Fatalf("system.0.text = %q, want reminder. Output: %s", got, string(out))
	}
	for _, m := range ojson.GetBytesNoCopy(out, "messages").Array() {
		if m.Get("role").String() == "system" {
			t.Fatalf("legacy model must not emit role=system turn. Output: %s", string(out))
		}
	}
}

func TestConvertOpenAIRequestToClaude_MidSessionSystemPreservesCacheControl(t *testing.T) {
	inputJSON := []byte(`{"messages":[
		{"role":"user","content":"q1"},
		{"role":"system","cache_control":{"type":"ephemeral"},"content":[
			{"type":"text","text":"part 1"},
			{"type":"text","text":"   "}
		]}
	]}`)
	out, err := ConvertOpenAIRequestToClaude("claude-opus-5-5", inputJSON, false)
	if err != nil {
		t.Fatalf("ConvertOpenAIRequestToClaude() error = %v", err)
	}
	if got := ojson.GetBytesNoCopy(out, "messages.1.role").String(); got != "system" {
		t.Fatalf("messages.1.role = %q, want system; output=%s", got, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "messages.1.content.0.cache_control.type").String(); got != "ephemeral" {
		t.Fatalf("messages.1.content.0.cache_control.type = %q, want ephemeral; output=%s", got, string(out))
	}
}

func TestConvertOpenAIRequestEnvelopeToClaude_WithTopLevelSystemItemsOverride(t *testing.T) {
	inputJSON := []byte(`{"messages":[
		{"role":"system","content":"S1"},
		{"role":"user","content":"q1"},
		{"role":"developer","content":"D1"},
		{"role":"system","content":"S2"}
	]}`)

	cases := []struct {
		name         string
		ctx          context.Context
		model        string
		wantTopLevel bool
	}{
		{name: "pinned top-level overrides modern model", ctx: WithTopLevelSystemItems(context.Background(), true), model: "claude-opus-5-5", wantTopLevel: true},
		{name: "pinned in-place overrides legacy model", ctx: WithTopLevelSystemItems(context.Background(), false), model: "claude-sonnet-4-5", wantTopLevel: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := ConvertOpenAIRequestEnvelopeToClaude(tc.ctx, sdktranslator.RequestEnvelope{
				Format: sdktranslator.FormatOpenAI,
				Model:  tc.model,
				Body:   inputJSON,
			})
			if env.Err != nil {
				t.Fatalf("ConvertOpenAIRequestEnvelopeToClaude() error = %v", env.Err)
			}
			if tc.wantTopLevel {
				if got := ojson.GetBytesNoCopy(env.Body, "system.#.text").Raw; got != `["S1","D1","S2"]` {
					t.Fatalf("system = %s, want [S1,D1,S2]; body=%s", got, string(env.Body))
				}
				if got := ojson.GetBytesNoCopy(env.Body, "messages.#.role").Raw; got != `["user"]` {
					t.Fatalf("messages roles = %s, want [user]; body=%s", got, string(env.Body))
				}
				return
			}
			if got := ojson.GetBytesNoCopy(env.Body, "system.#.text").Raw; got != `["S1"]` {
				t.Fatalf("system = %s, want [S1]; body=%s", got, string(env.Body))
			}
			if got := ojson.GetBytesNoCopy(env.Body, "messages.#.role").Raw; got != `["user","system","system"]` {
				t.Fatalf("messages roles = %s, want [user,system,system]; body=%s", got, string(env.Body))
			}
		})
	}
}
