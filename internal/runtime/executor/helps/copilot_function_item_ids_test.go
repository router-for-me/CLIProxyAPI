package helps

import (
	"strconv"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func TestCopilotFunctionItemIDsRewrite(t *testing.T) {
	long := strings.Repeat("X", 424)
	call := func(id, callID string) string {
		return `{"type":"function_call","id":"` + id + `","call_id":"` + callID + `","name":"lookup","arguments":"{}"}`
	}
	t.Run("response", func(t *testing.T) {
		const message = `{"type":"message","id":"msg_1","role":"assistant","content":[]}`
		const reasoning = `{"type":"reasoning","id":"rs_1","encrypted_content":"opaque"}`
		const custom = `{"type":"custom_tool_call","id":"ctc_1","call_id":"call_custom","name":"patch"}`
		body := `{"id":"resp_1","output":[` + reasoning + `,` + call(long, "call_a") + `,` + message + `,` + call("fc_keep", "call_b") + `,` + custom + `]}`
		var ids CopilotFunctionItemIDs
		out := ojson.ParseBytes(ids.Rewrite([]byte(body)))
		for i, want := range []string{"rs_1", "fc_call_a", "msg_1", "fc_call_b", "ctc_1"} {
			if got := out.Get("output." + strconv.Itoa(i) + ".id").String(); got != want {
				t.Errorf("output.%d.id = %q, want %q", i, got, want)
			}
		}
		if got := out.Get("output.1.call_id").String(); got != "call_a" {
			t.Errorf("call_id = %q", got)
		}
		if out.Get("output.0.encrypted_content").String() != "opaque" || out.Get("id").String() != "resp_1" {
			t.Errorf("rewrite changed unrelated fields: %s", out.Raw)
		}
	})
	t.Run("stream", func(t *testing.T) {
		var ids CopilotFunctionItemIDs
		rewrite := func(event string) ojson.Result { return ojson.ParseBytes(ids.Rewrite([]byte(event))) }
		item := call(long, "call_a")
		for _, tc := range []struct{ event, path, want string }{
			{`{"type":"response.output_item.added","output_index":0,"item":` + item + `}`, "item.id", "fc_call_a"},
			{`{"type":"response.function_call_arguments.delta","item_id":"` + long + `","delta":"{"}`, "item_id", "fc_call_a"},
			{`{"type":"response.function_call_arguments.done","item_id":"` + long + `","arguments":"{}"}`, "item_id", "fc_call_a"},
			{`{"type":"response.output_item.done","output_index":0,"item":` + item + `}`, "item.id", "fc_call_a"},
			{`{"type":"response.completed","response":{"output":[` + item + `]}}`, "response.output.0.id", "fc_call_a"},
			// An unrelated item keeps its identity, as does text that mentions a function call.
			{`{"type":"response.function_call_arguments.delta","item_id":"fc_other","delta":"{"}`, "item_id", "fc_other"},
			{`{"type":"response.output_text.delta","item_id":"msg_1","delta":"function_call"}`, "item_id", "msg_1"},
		} {
			if got := rewrite(tc.event).Get(tc.path).String(); got != tc.want {
				t.Errorf("%s: %s = %q, want %q", ojson.Get(tc.event, "type").String(), tc.path, got, tc.want)
			}
		}
		if got := rewrite(`{"type":"response.completed","response":{"output":[]}}`); got.Get("response.output").Raw != "[]" {
			t.Errorf("empty output changed: %s", got.Raw)
		}
	})
	t.Run("unchanged", func(t *testing.T) {
		for name, body := range map[string]string{
			"already rebuilt":   `{"output":[` + call("fc_call_a", "call_a") + `]}`,
			"no item ID":        `{"output":[{"type":"function_call","call_id":"call_a","name":"lookup"}]}`,
			"no call ID":        `{"output":[` + call(long, "") + `]}`,
			"call ID too long":  `{"output":[` + call(long, strings.Repeat("c", 62)) + `]}`,
			"call ID not valid": `{"output":[` + call(long, "call a/b") + `]}`,
			"no function call":  `{"output":[{"type":"message","id":"msg_1"}]}`,
			"not JSON":          `data`,
		} {
			var ids CopilotFunctionItemIDs
			if got := string(ids.Rewrite([]byte(body))); got != body {
				t.Errorf("%s: got %s", name, got)
			}
		}
	})
}
