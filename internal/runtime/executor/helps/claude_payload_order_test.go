package helps

import (
	"slices"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func topKeysForOrderTest(t *testing.T, raw []byte) []string {
	t.Helper()
	if !ojson.ValidBytes(raw) {
		t.Fatalf("invalid JSON: %s", string(raw))
	}
	root := ojson.ParseBytes(raw)
	var keys []string
	root.ForEach(func(k, _ ojson.Result) bool {
		keys = append(keys, k.String())
		return true
	})
	return keys
}

func TestOrderClaudeTopLevelKeysBytes(t *testing.T) {
	t.Parallel()

	t.Run("reorders full native key set into Claude Code order", func(t *testing.T) {
		raw := []byte(`{"stream":true,"diagnostics":{"previous_message_id":null},"output_config":{"effort":"low"},"context_management":{"edits":[]},"thinking":{"type":"adaptive"},"max_tokens":64,"metadata":{"user_id":"u"},"tools":[],"system":[{"type":"text","text":"s"}],"messages":[{"role":"user","content":"hi"}],"model":"claude-sonnet-5-5"}`)
		out := OrderClaudeTopLevelKeysBytes(raw)
		got := topKeysForOrderTest(t, out)
		want := []string{"model", "messages", "system", "tools", "metadata", "max_tokens", "thinking", "context_management", "output_config", "diagnostics", "stream"}
		if !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("skips absent keys and preserves special and extra keys including leading quotes", func(t *testing.T) {
		raw := []byte(`{"model":"m","stream":true,"\"q":1,"a.b":2,"0":"zero","-1":"neg","#hash":5,"a#b":6,":colon":7,"a\\b":3,"a\"b":4,"a\nb":8,"max_tokens":64,"messages":[],"diagnostics":{"previous_message_id":null},"system":[],"metadata":{}}`)
		out := OrderClaudeTopLevelKeysBytes(raw)
		got := topKeysForOrderTest(t, out)
		want := []string{"model", "messages", "system", "metadata", "max_tokens", `"q`, "a.b", "0", "-1", "#hash", "a#b", ":colon", `a\b`, `a"b`, "a\nb", "diagnostics", "stream"}
		if !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v (json=%s)", got, want, string(out))
		}
		if v := ojson.GetBytes(out, "model").String(); v != "m" {
			t.Errorf("model = %q, want m", v)
		}
		if v := ojson.GetBytes(out, ojson.Escape(`"q`)).Int(); v != 1 {
			t.Errorf(`"q = %d, want 1`, v)
		}
		if v := ojson.GetBytes(out, ojson.Escape("a.b")).Int(); v != 2 {
			t.Errorf("a.b = %d, want 2", v)
		}
		if v := ojson.GetBytes(out, "0").String(); v != "zero" {
			t.Errorf("0 = %q, want zero", v)
		}
		if v := ojson.GetBytes(out, ":colon").Int(); v != 7 {
			t.Errorf(":colon = %d, want 7", v)
		}
	})

	t.Run("leading-quote key after stream never drops preceding model field", func(t *testing.T) {
		raw := []byte(`{"model":"m","stream":true,"\"q":1,"messages":[]}`)
		out := OrderClaudeTopLevelKeysBytes(raw)
		got := topKeysForOrderTest(t, out)
		want := []string{"model", "messages", `"q`, "stream"}
		if !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v (json=%s)", got, want, string(out))
		}
		if v := ojson.GetBytes(out, "model").String(); v != "m" {
			t.Fatalf("model = %q, want m (json=%s)", v, string(out))
		}
		if v := ojson.GetBytes(out, ojson.Escape(`"q`)).Int(); v != 1 {
			t.Fatalf(`"q = %d, want 1 (json=%s)`, v, string(out))
		}
	})

	t.Run("already ordered payload is byte-identical fast path", func(t *testing.T) {
		orig := `{"model":"m","messages":[],"system":[{"type":"text","text":"<tag> & ok"}],"tools":[],"metadata":{},"max_tokens":64,"diagnostics":{"previous_message_id":null},"stream":true}`
		out := OrderClaudeTopLevelKeysBytes([]byte(orig))
		if string(out) != orig {
			t.Fatalf("already ordered body changed:\n got: %s\nwant: %s", string(out), orig)
		}
	})

	t.Run("leaves duplicate, empty-key, malformed, or non-object payloads untouched", func(t *testing.T) {
		for _, raw := range []string{
			`{"max_tokens":1,"metadata":{"user_id":"a"},"metadata":{"user_id":"b"},"model":"m"}`,
			`{"max_tokens":1,"":true,"model":"m"}`,
			`{"max_tokens":1,"model":"m"`,
			`[1,2,3]`,
			``,
		} {
			out := OrderClaudeTopLevelKeysBytes([]byte(raw))
			if string(out) != raw {
				t.Fatalf("body changed for unsafe/non-object input:\n got: %s\nwant: %s", string(out), raw)
			}
		}
	})
}

func TestMoveClaudeTopLevelKeyBeforeBytes(t *testing.T) {
	t.Parallel()

	t.Run("moves diagnostics immediately before stream preserving client order", func(t *testing.T) {
		raw := []byte(`{"model":"m","max_tokens":64,"output_config":{"effort":"low"},"stream":true,"diagnostics":{"previous_message_id":null}}`)
		out := MoveClaudeTopLevelKeyBeforeBytes(raw, "diagnostics", "stream")
		got := topKeysForOrderTest(t, out)
		want := []string{"model", "max_tokens", "output_config", "diagnostics", "stream"}
		if !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("moves diagnostics before stream when stream is first key", func(t *testing.T) {
		raw := []byte(`{"stream":true,"model":"m","diagnostics":{"previous_message_id":null}}`)
		out := MoveClaudeTopLevelKeyBeforeBytes(raw, "diagnostics", "stream")
		got := topKeysForOrderTest(t, out)
		want := []string{"diagnostics", "stream", "model"}
		if !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("preserves all fields when leading-quote key follows stream", func(t *testing.T) {
		raw := []byte(`{"model":"m","stream":true,"\"q":1,"messages":[],"diagnostics":{"previous_message_id":null}}`)
		out := MoveClaudeTopLevelKeyBeforeBytes(raw, "diagnostics", "stream")
		got := topKeysForOrderTest(t, out)
		want := []string{"model", "diagnostics", "stream", `"q`, "messages"}
		if !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v (json=%s)", got, want, string(out))
		}
		if v := ojson.GetBytes(out, "model").String(); v != "m" {
			t.Fatalf("model = %q, want m (json=%s)", v, string(out))
		}
		if v := ojson.GetBytes(out, ojson.Escape(`"q`)).Int(); v != 1 {
			t.Fatalf(`"q = %d, want 1 (json=%s)`, v, string(out))
		}
	})

	t.Run("is a byte-identical no-op when diagnostics already precedes stream or either key is absent", func(t *testing.T) {
		for _, raw := range []string{
			`{"model":"m","diagnostics":{"previous_message_id":"old"},"max_tokens":64,"stream":true}`,
			`{"model":"m","output_config":{"effort":"low"},"diagnostics":{"previous_message_id":null}}`,
			`{"model":"m","stream":true}`,
		} {
			out := MoveClaudeTopLevelKeyBeforeBytes([]byte(raw), "diagnostics", "stream")
			if string(out) != raw {
				t.Fatalf("no-op input changed:\n got: %s\nwant: %s", string(out), raw)
			}
		}
	})

	t.Run("leaves duplicate-key, malformed, empty-key, or empty-arg inputs untouched", func(t *testing.T) {
		dup := `{"model":"m","metadata":{"user_id":"a"},"metadata":{"user_id":"b"},"stream":true,"diagnostics":{"previous_message_id":null}}`
		if got := string(MoveClaudeTopLevelKeyBeforeBytes([]byte(dup), "diagnostics", "stream")); got != dup {
			t.Fatalf("dup changed: %s", got)
		}
		malformed := `{"model":"m","stream":true,"diagnostics":{"previous_message_id":null}`
		if got := string(MoveClaudeTopLevelKeyBeforeBytes([]byte(malformed), "diagnostics", "stream")); got != malformed {
			t.Fatalf("malformed changed: %s", got)
		}
		simple := `{"model":"m","stream":true,"diagnostics":{"previous_message_id":null}}`
		if got := string(MoveClaudeTopLevelKeyBeforeBytes([]byte(simple), "diagnostics", "")); got != simple {
			t.Fatalf("empty beforeKey changed: %s", got)
		}
	})
}
