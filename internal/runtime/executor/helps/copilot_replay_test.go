package helps

import (
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	x "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	tr "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestCopilotChatReplayConflicts(t *testing.T) {
	newCopilotTestKV(t)
	const prefix = `{"model":"m","messages":[{"role":"user","content":"read"}]}`
	const message = `{"role":"assistant","tool_calls":[{"id":"a","function":{"name":"read","arguments":"{ \"n\": 1 }"}}]}`
	opts := x.Options{SourceFormat: tr.FormatClaude, Metadata: map[string]any{x.CanonicalSessionIDMetadataKey: "session"}}
	for _, mode := range []string{"local", "Home"} {
		t.Run(mode, func(t *testing.T) {
			turns := NewCopilotTurnLinks()
			plan := &CopilotAutoPlan{selection: &copilot.AutoSelection{ExpiresAt: time.Now().Add(time.Hour)}}
			if mode == "Home" {
				plan.store = &copilotAutoStore{now: time.Now}
			}
			open := func() *CopilotTurnLinks {
				t.Helper()
				links, err := turns.ReplayForPlan(t.Context(), plan, "replay")
				if err != nil {
					t.Fatal(err)
				}
				return links
			}
			const issued = `{"n":1}`
			const echoed = `{ "n": 1 }`
			for _, tc := range []struct{ args, signature, wantArgs, wantSignature string }{
				{issued, "first", issued, "first"},
				{`{"n": 1}`, "first", echoed, "first"},
				{issued, "conflict", echoed, ""},
				{issued, "first", echoed, ""},
			} {
				writer := open()
				reply := ojson.NewDocString(`{"choices":[{}]}`)
				_ = reply.SetRaw("choices.0.message", message)
				_ = reply.Set("choices.0.message.tool_calls.0.function.arguments", tc.args)
				_ = reply.Set("choices.0.message.tool_calls.0.extra_content.google.thought_signature", tc.signature)
				writer.NewChatCapture("account", opts, ojson.Parse(prefix)).Observe(ojson.ParseBytes(reply.Bytes()))
				if err := writer.FlushReplay(t.Context()); err != nil {
					t.Fatal(err)
				}
				plan.replayExisting = true
				request := ojson.NewDocString(prefix)
				_ = request.SetRaw("messages.-1", message)
				open().RestoreChatReplay(request, "account", opts, CopilotTurnInput{})
				call := request.Get("messages.1.tool_calls.0")
				if args, sig := call.Get("function.arguments").String(), call.Get("extra_content.google.thought_signature").String(); args != tc.wantArgs || sig != tc.wantSignature {
					t.Fatalf("after %q / %q: got args %q and signature %q, want %q and %q", tc.args, tc.signature, args, sig, tc.wantArgs, tc.wantSignature)
				}
			}
		})
	}
}

func TestCopilotGrokLocalReplayAliasConflict(t *testing.T) {
	grok := &CopilotGrokResponses{scope: uuid.New(), turns: NewCopilotTurnLinks()}
	_, err := grok.RestoreStream([]byte(`{"type":"response.output_item.done","item":{"id":"one","type":"reasoning","encrypted_content":"early"}}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"one", "two"} {
		terminal := ojson.NewDocString(`{"output":[{"type":"reasoning","encrypted_content":"final"}]}`)
		_ = terminal.Set("output.0.id", id)
		if errRestore := grok.RestoreResponse(terminal); errRestore != nil {
			t.Fatal(errRestore)
		}
		for _, token := range []string{"early", "final"} {
			doc := ojson.NewDocString(`{"input":[{"type":"reasoning"}]}`)
			_ = doc.Set("input.0.encrypted_content", token)
			grok.restoreReasoning(doc, "input.0", doc.Get("input.0"))
			if got := doc.Get("input.0.id").String(); id == "one" && got != id || id == "two" && got != "" {
				t.Fatalf("token %q after terminal item %q restored id %q", token, id, got)
			}
		}
	}
}

func TestCopilotParallelParentsAcrossRoutes(t *testing.T) {
	links := NewCopilotTurnLinks()
	opts := x.Options{Metadata: map[string]any{x.CanonicalSessionIDMetadataKey: "session"}}
	parent := func(resp string, calls string) CopilotTurn {
		turn := links.Resolve("account", CopilotTurnInput{Initiator: "user"}, opts, tr.FormatOpenAIResponse, ojson.Result{})
		links.Observe(turn, tr.FormatOpenAIResponse, ojson.Parse(`{"id":"`+resp+`","output":[`+calls+`]}`))
		return turn
	}
	one := parent("resp1", `{"call_id":"a"},{"call_id":"b"}`)
	two := parent("resp2", `{"call_id":"c"}`)
	batch := func(f tr.Format, ids []string, prev string) string {
		d := ojson.NewDocString(`{}`)
		var results []map[string]string
		for _, id := range ids {
			switch f {
			case tr.FormatOpenAI:
				results = append(results, map[string]string{"role": "tool", "tool_call_id": id})
			case tr.FormatOpenAIResponse:
				results = append(results, map[string]string{"type": "function_call_output", "call_id": id})
			case tr.FormatClaude:
				results = append(results, map[string]string{"type": "tool_result", "tool_use_id": id})
			}
		}
		switch f {
		case tr.FormatOpenAIResponse:
			_ = d.Set("input", results)
			if prev != "" {
				_ = d.Set("previous_response_id", prev)
			}
		case tr.FormatClaude:
			_ = d.Set("messages", []any{map[string]any{"role": "user", "content": results}})
		default:
			_ = d.Set("messages", results)
		}
		return d.String()
	}
	formats := []tr.Format{tr.FormatOpenAI, tr.FormatClaude, tr.FormatOpenAIResponse}
	for _, from := range formats {
		for _, to := range formats {
			for _, tc := range []struct {
				ids   []string
				prev  string
				reuse bool
			}{{[]string{"b", "a"}, "", true}, {[]string{"a", "c"}, "", false}, {[]string{"c", "a"}, "", false}, {[]string{"unknown", "b"}, "", false}, {[]string{"b", "b"}, "", false}, {[]string{""}, "", false}, {[]string{"c"}, "resp1", false}, {[]string{"unknown", "a"}, "resp1", true}} {
				if tc.prev != "" && to != tr.FormatOpenAIResponse {
					continue
				}
				src := batch(from, tc.ids, tc.prev)
				input := ParseCopilotTurnInput([]byte(src), from, CopilotFixedModel)
				got := links.Resolve("account", input, opts, to, ojson.Parse(batch(to, tc.ids, tc.prev)))
				if (got == one) != tc.reuse || got == two {
					t.Errorf("%s -> %s ids=%v previous=%s reused unexpected parent", from, to, tc.ids, tc.prev)
				}
			}
		}
	}
}

func TestCopilotRecycledChatIDsRequireCompletePairs(t *testing.T) {
	const assistant = `{"role":"assistant","tool_calls":[{"id":"tool:0","function":{"name":"sample","arguments":"{}"}}]}`
	const result = `{"role":"tool","tool_call_id":"tool:0","content":"ok"}`
	const user = `{"role":"user","content":"again"}`
	for _, tc := range []struct {
		tail string
		want bool
	}{{assistant + "," + result, true}, {assistant, false}, {assistant + "," + user + "," + result, false}, {assistant + "," + result + "," + result, false}} {
		doc := ojson.NewDocString(`{"messages":[` + assistant + "," + result + "," + user + "," + tc.tail + "]}")
		input := ParseCopilotTurnInput(doc.Bytes(), tr.FormatOpenAI, CopilotFixedModel)
		input.UniqueChatToolIDs(doc, false)
		if (doc.Get("messages.3.tool_calls.0.id").String() == "tool:1") != tc.want {
			t.Fatal("incorrect call ID rewrite")
		}
		if tc.want {
			if doc.Get("messages.4.tool_call_id").String() != "tool:1" {
				t.Fatal("unpaired result")
			}
			ids, ok := input.wireCalls(tr.FormatOpenAI, doc.Get("messages"))
			if !ok || len(ids) != 1 || ids[0] != "tool:0" {
				t.Fatal("lost issued ID for parent lookup")
			}
			_ = doc.Set("messages.4.tool_call_id", "tool:0")
			if _, ok = input.wireCalls(tr.FormatOpenAI, doc.Get("messages")); ok {
				t.Fatal("accepted substituted result")
			}
		}
	}
}

func TestCopilotFusionChatDraftReplayAcrossBatches(t *testing.T) {
	links := NewCopilotTurnLinks()
	opts := x.Options{Metadata: map[string]any{x.CanonicalSessionIDMetadataKey: "session"}}
	public := ojson.NewDocString(`{"model":"m","messages":[{"role":"user","content":"Read both values"}]}`)
	wire := public
	for _, id := range []string{"a", "b"} {
		capture := links.NewChatCapture("draft", opts, ojson.Parse(wire.String()))
		capture.DraftTools = true
		reply := ojson.NewDocString(`{"choices":[{"message":{"role":"assistant","tool_calls":[{"function":{"name":"lookup","arguments":"{}"}}]}}]}`)
		_ = reply.Set("choices.0.message.content", "draft-"+id)
		_ = reply.Set("choices.0.message.reasoning_opaque", "opaque-"+id)
		_ = reply.Set("choices.0.message.tool_calls.0.id", id)
		_ = reply.Set("choices.0.message.tool_calls.0.extra_content.google.thought_signature", "signature-"+id)
		visible := (FusionOutput{Body: reply.Bytes()}).ToolBody(tr.FormatOpenAI, false, capture.Observe)
		if strings.Contains(string(visible), "draft-") || strings.Contains(string(visible), "opaque-") || strings.Contains(string(visible), "signature-") {
			t.Fatalf("private tool state reached the client: %s", visible)
		}
		_ = public.SetRaw("messages.-1", ojson.GetBytesNoCopy(visible, "choices.0.message").Raw)
		_ = public.Set("messages.-1", map[string]string{"role": "tool", "tool_call_id": id, "content": "done"})
		wire = ojson.NewDoc(public.Bytes())
		links.RestoreChatReplay(wire, "draft", opts, CopilotTurnInput{})
	}
	for _, msg := range wire.Get("messages").Array() {
		if id := msg.Get("tool_calls.0.id").String(); id != "" {
			if msg.Get("content").String() != "draft-"+id || msg.Get("reasoning_opaque").String() != "opaque-"+id || msg.Get("tool_calls.0.extra_content.google.thought_signature").String() != "signature-"+id {
				t.Fatalf("tool batch %s lost its private state", id)
			}
		}
	}
}

func TestCopilotLateSignaturesAndReplayIsolation(t *testing.T) {
	links := NewCopilotTurnLinks()
	const start = `{"model":"m","messages":[{"role":"user","content":"start"}]}`
	const message = `{"role":"assistant","content":null,"tool_calls":[{"id":"a","function":{"name":"look","arguments":"{\"y\":2,\"x\":1}"}},{"id":"b","function":{"name":"read","arguments":"{}"}}]}`
	scope := func(caller, session string) x.Options {
		return x.Options{Metadata: map[string]any{x.CanonicalSessionIDMetadataKey: session, x.CallerScopeMetadataKey: caller}}
	}
	opts := scope("caller", "session")
	record := func(prefix, opaque string) {
		c := links.NewChatCapture("account", opts, ojson.Parse(prefix))
		if c == nil {
			t.Fatal("no capture")
		}
		for _, chunk := range []string{`{"delta":{"tool_calls":[{"index":1,"id":"b","function":{"name":"read","arguments":"{}"}}],"reasoning_text":"visible "}}`, `{"delta":{"tool_calls":[{"index":0,"id":"a","function":{"name":"look","arguments":"{\"x\":1,"}}],"reasoning_text":"trace","reasoning_opaque":"` + opaque + `"}}`, `{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"y\":2}"}}]}}`, `{"delta":{"tool_calls":[{"index":0,"extra_content":{"google":{"thought_signature":"signature-` + opaque + `"}}}]}}`, `{"delta":{},"finish_reason":"tool_calls"}`} {
			c.Observe(ojson.Parse(`{"choices":[` + chunk + `]}`))
		}
	}
	record(start, "first")
	d := ojson.NewDocString(start)
	_ = d.SetRaw("messages.-1", message)
	for _, tc := range []struct {
		name, account string
		opts          x.Options
		path, value   string
		ok            bool
	}{{"exact", "account", opts, "", "", true}, {"another account", "different", opts, "", "", false}, {"caller", "account", scope("other", "session"), "", "", false}, {"session", "account", scope("caller", "another"), "", "", false}, {"unscoped", "account", x.Options{}, "", "", false}, {"model", "account", opts, "model", "another", false}, {"name", "account", opts, "messages.1.tool_calls.1.function.name", "changed", false}, {"args", "account", opts, "messages.1.tool_calls.0.function.arguments", "{\"x\":2}", false}, {"history", "account", opts, "messages.0.content", "another prompt", false}} {
		t.Run(tc.name, func(t *testing.T) {
			q := ojson.NewDoc(d.Bytes())
			if tc.path != "" {
				_ = q.Set(tc.path, tc.value)
			}
			links.RestoreChatReplay(q, tc.account, tc.opts, CopilotTurnInput{})
			a := q.Get("messages.1")
			if (a.Get("reasoning_opaque").String() == "first") != tc.ok || (a.Get("reasoning_text").String() == "visible trace") != tc.ok || (a.Get("tool_calls.0.extra_content.google.thought_signature").String() == "signature-first") != tc.ok || a.Get("tool_calls.1.extra_content").Exists() {
				t.Fatal("incorrect replay state")
			}
		})
	}
	// Reusing IDs later in the same transcript must preserve both historical batches.
	_ = d.SetRaw("messages.-1", `{"role":"tool","tool_call_id":"a","content":"done"}`)
	_ = d.SetRaw("messages.-1", `{"role":"tool","tool_call_id":"b","content":"done"}`)
	_ = d.SetRaw("messages.-1", `{"role":"user","content":"again"}`)
	record(d.String(), "second")
	_ = d.SetRaw("messages.-1", message)
	links.RestoreChatReplay(d, "account", opts, CopilotTurnInput{})
	if d.Get("messages.1.reasoning_opaque").String() != "first" || d.Get("messages.5.reasoning_opaque").String() != "second" {
		t.Fatal("recycled ID stole a previous signature")
	}
	record(start, "conflict")
	q := ojson.NewDocString(start)
	_ = q.SetRaw("messages.-1", message)
	links.RestoreChatReplay(q, "account", opts, CopilotTurnInput{})
	if strings.Contains(q.String(), "reasoning_opaque") {
		t.Fatal("ambiguous retry restored a signature")
	}
}
